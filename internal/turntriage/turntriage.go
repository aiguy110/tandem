// Package turntriage asks a decision model what a finished agent turn needs
// from the user, so the notifications rail can sort turn-end cards
// (docs/turn-triage.md).
package turntriage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/aiguy110/tandem/internal/config"
)

// Bins a turn-end can fall into.
const (
	BinBlocked          = "blocked"
	BinNeedsDecision    = "needs_decision"
	BinNextSteps        = "next_steps"
	BinQuestionAnswered = "question_answered"
	BinTaskDone         = "task_done"
	BinWaiting          = "waiting"
)

// QuestionsVersion identifies the questions below in stored verdicts. Change
// it whenever their wording changes: scores are only comparable within one
// version, model and backend.
const QuestionsVersion = "2026-12-26"

const (
	// awaitedWeight lifts an answer the user is waiting to read above routine
	// completions without letting it outrank something they must act on.
	awaitedWeight = 0.3
	// foldBelow is the score under which a card starts folded.
	foldBelow = 0.2
	// needsUserFrom is the needs probability from which a turn may interrupt
	// the user or wake an agent. It favors missing a turn over a false alarm.
	needsUserFrom = 0.7

	// The model reads at most 16K tokens. The end of a reply carries its
	// questions and offers, so it gets most of the room.
	userHead, userTail   = 1000, 1000
	replyHead, replyTail = 3000, 9000

	attempts         = 3
	attemptTimeout   = 20 * time.Second
	maxResponseBytes = 1 << 20
)

type question struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

var binCriteria = map[string]string{
	BinBlocked:          "The agent could not finish what the user asked and cannot continue until the user does something or supplies something: access, a login, information, a physical step.",
	BinNeedsDecision:    "The agent needs the user to choose, approve or answer a question before it can finish what the user asked for.",
	BinNextSteps:        "What the user asked for is done or answered, and the agent offers or suggests optional further work. If the user never replies, nothing they asked for is left undone.",
	BinQuestionAnswered: "The user asked a question or wanted information, and the agent answered it. It offers nothing further.",
	BinTaskDone:         "The user asked for work to be carried out, and the agent reports that it is finished. It offers nothing further.",
	BinWaiting:          "The agent has not finished but will continue by itself later: it is waiting for another agent, a background job, a timer or a build, and needs nothing from the user.",
}

var questions = map[string]question{
	"bin": {Type: "choice", Instructions: "An AI agent working for a user just ended its turn with final_reply. Which description fits best?", Criteria: binCriteria},
	"needs": {Type: "noul",
		Instructions: "Does the agent's final_reply need a response, decision or action from the user?"},
	"awaited": {Type: "noul",
		Instructions: "Is final_reply mainly information the user asked for and is waiting to read?",
		Criteria: map[string]string{
			"true":  "The user asked a question, or asked for an explanation, opinion, research or findings, and final_reply contains the answer.",
			"false": "The user asked for work to be carried out, or an automated message or another agent started the turn, and final_reply reports on it.",
		}},
}

// ValidBin reports whether bin names one of the bins.
func ValidBin(bin string) bool { return binCriteria[bin] != "" }

// Turn is the text a verdict is based on.
type Turn struct {
	UserMessage string
	FinalReply  string
	// PreviousEnd is the event at which the turn before this one ended, or 0.
	PreviousEnd int64
	// PromptID is the queued prompt that started the turn, "" if unknown.
	PromptID string
	// MessagedPerson reports that the agent sent someone a message during
	// the turn, which reached them without its final reply.
	MessagedPerson bool
}

// Verdict is the model's judgement of one turn.
type Verdict struct {
	Bin           string
	Probabilities map[string]float64
	Needs         float64 // probability that the user has to respond or act
	Awaited       float64 // probability that the user is waiting to read it
	Model         string
	Backend       string // the provider that served the model
}

// Score ranks a turn by how much it needs the user, from 0 to 1.
func (v Verdict) Score() float64 { return v.Needs + (1-v.Needs)*awaitedWeight*v.Awaited }

// NeedsUser reports whether the turn surely enough needs the user to act.
func (v Verdict) NeedsUser() bool { return v.Needs >= needsUserFrom }

// Folded reports whether the turn's card starts folded.
func (v Verdict) Folded() bool { return v.Score() < foldBelow }

// Client asks a decision endpoint for verdicts.
type Client struct {
	config config.TurnTriageConfig
	client *http.Client
	retry  time.Duration
}

func New(cfg config.TurnTriageConfig) (*Client, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("turn triage endpoint must be an absolute HTTP(S) URL")
	}
	if cfg.Model == "" {
		return nil, errors.New("turn triage model is required")
	}
	return &Client{config: cfg, client: &http.Client{Timeout: attemptTimeout}, retry: time.Second}, nil
}

// Judge asks the model about one turn. It retries rate limits, server errors
// and network failures.
func (c *Client) Judge(ctx context.Context, turn Turn) (Verdict, error) {
	body, err := json.Marshal(map[string]any{
		"model": c.config.Model,
		"state": map[string]string{
			"user_message": clip(turn.UserMessage, userHead, userTail),
			"final_reply":  clip(turn.FinalReply, replyHead, replyTail),
		},
		"questions": questions,
	})
	if err != nil {
		return Verdict{}, err
	}
	for attempt := 1; ; attempt++ {
		verdict, retry, err := c.ask(ctx, body)
		if err == nil || !retry || attempt == attempts {
			return verdict, err
		}
		select {
		case <-ctx.Done():
			return Verdict{}, ctx.Err()
		case <-time.After(c.retry << (attempt - 1)):
		}
	}
}

func (c *Client) ask(ctx context.Context, body []byte) (verdict Verdict, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.config.Endpoint, bytes.NewReader(body))
	if err != nil {
		return Verdict{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return Verdict{}, ctx.Err() == nil, fmt.Errorf("request turn verdict: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The body may echo the turn's text, so it stays out of the error.
		return Verdict{}, resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
			fmt.Errorf("turn verdict request failed with status %d", resp.StatusCode)
	}
	var out struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Answers  struct {
			Bin struct {
				Choice        string             `json:"choice"`
				Probabilities map[string]float64 `json:"probabilities"`
			} `json:"bin"`
			Needs, Awaited struct {
				Noul *float64 `json:"noul"`
			}
		} `json:"answers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		return Verdict{}, false, fmt.Errorf("decode turn verdict: %w", err)
	}
	a := out.Answers
	if !ValidBin(a.Bin.Choice) || a.Needs.Noul == nil || a.Awaited.Noul == nil {
		return Verdict{}, false, errors.New("turn verdict response is missing an answer")
	}
	return Verdict{Bin: a.Bin.Choice, Probabilities: a.Bin.Probabilities, Needs: *a.Needs.Noul, Awaited: *a.Awaited.Noul,
		Model: out.Model, Backend: out.Provider}, false, nil
}

func clip(text string, head, tail int) string {
	if len(text) <= head+tail {
		return text
	}
	runes := []rune(text)
	if len(runes) <= head+tail {
		return text
	}
	return string(runes[:head]) + "\n[...]\n" + string(runes[len(runes)-tail:])
}
