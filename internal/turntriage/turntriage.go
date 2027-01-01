// Package turntriage asks a decision model what a finished agent turn needs
// from the user, so the notifications rail can sort turn-end cards
// (docs/turn-triage.md).
package turntriage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/store"
)

// Bins a turn-end can fall into.
//
//ts:name TurnBin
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
const QuestionsVersion = "2026-12-30"

const (
	// awaitedWeight lifts an answer the user is waiting to read above routine
	// completions without letting it outrank something they must act on.
	awaitedWeight = 0.3
	// foldBelow is the score under which a card starts folded.
	foldBelow = 0.2
	// needsUserFrom is the needs probability from which a turn may interrupt
	// the user or wake an agent. It favors missing a turn over a false alarm.
	needsUserFrom = 0.7
	// redundantFrom is the probability from which a request counts as saying
	// nothing the final reply does not. It favors keeping the request.
	redundantFrom = 0.8

	// Attempts is how often the endpoint backend asks before giving up.
	Attempts = 3
	// DefaultTimeout bounds one request of the endpoint backend.
	DefaultTimeout   = 20 * time.Second
	maxResponseBytes = 1 << 20
)

// limit bounds a piece of text in runes and in tokens, as tokenCosts counts.
type limit struct{ runes, tokens int }

// The end of a reply carries its questions and offers, so it gets most of the
// room. Prose reaches the rune limits first. The token limits are for tables,
// hashes and non-Latin text: with the questions, they keep a request within the
// 10,240 tokens a local model may be set up to read (docs/turn-triage.md).
var (
	userHead, userTail   = limit{1000, 750}, limit{1000, 750}
	replyHead, replyTail = limit{3000, 2000}, limit{9000, 5500}
	// A request takes its room from the head of the reply.
	requestHead, requestTail = limit{750, 500}, limit{750, 500}
	replyHeadWithRequest     = limit{1500, 1000}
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

// redundantQuestion is asked only about a turn with a request.
var redundantQuestion = question{Type: "noul",
	Instructions: "During its turn the agent sent the user attention_request, and then ended the turn with final_reply. Does final_reply already say everything the user needs from attention_request?",
	Criteria: map[string]string{
		"true":  "final_reply asks for or reports the same thing as attention_request, so a user who reads only final_reply misses nothing.",
		"false": "attention_request asks for something, or tells the user something they should know, that final_reply leaves out or only hints at.",
	}}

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
	// Request is the attention request the agent raised during the turn, if
	// the verdict should say whether the final reply repeats it.
	Request string
}

// Verdict is the model's judgement of one turn.
type Verdict struct {
	Bin           string
	Probabilities map[string]float64
	Needs         float64 // probability that the user has to respond or act
	Awaited       float64 // probability that the user is waiting to read it
	Redundant     float64 // probability that Turn.Request only repeats the reply; 0 if not asked
	Model         string
	Backend       string // the provider that served the model, or where it was reached
}

// Score ranks a turn by how much it needs the user, from 0 to 1.
func (v Verdict) Score() float64 { return v.Needs + (1-v.Needs)*awaitedWeight*v.Awaited }

// NeedsUser reports whether the turn surely enough needs the user to act.
func (v Verdict) NeedsUser() bool { return v.Needs >= needsUserFrom }

// RestatesRequest reports whether the final reply surely enough says all that
// the turn's request does.
func (v Verdict) RestatesRequest() bool { return v.Redundant >= redundantFrom }

// Folded reports whether the turn's card starts folded.
func (v Verdict) Folded() bool { return v.Score() < foldBelow }

// Placement returns a stored verdict as cards show it, with the user's
// correction applied.
func Placement(v store.TurnVerdict) attention.TurnTriage {
	needsUser := Verdict{Needs: v.Needs}.NeedsUser()
	triage := attention.TurnTriage{Bin: v.Bin, Score: v.Score, Folded: v.Folded, NeedsUser: &needsUser}
	if corrected, err := Correct(triage, v.CorrectedBin, v.CorrectedRank); err == nil {
		return corrected
	}
	return triage // not corrected
}

// Correct applies the user's correction: the bin the turn belongs in, or
// whether it should have ranked "higher" or "lower".
func Correct(triage attention.TurnTriage, bin, rank string) (attention.TurnTriage, error) {
	needsUser := false
	switch {
	case bin != "" && rank == "" && ValidBin(bin):
		triage.Bin, triage.Folded = bin, false
		needsUser = bin == BinBlocked || bin == BinNeedsDecision
	case bin == "" && rank == "higher":
		triage.Score, triage.Folded = 1, false
		needsUser = true
	case bin == "" && rank == "lower":
		triage.Score, triage.Folded = 0, true
	default:
		return attention.TurnTriage{}, fmt.Errorf("unknown correction: bin %q, rank %q", bin, rank)
	}
	triage.NeedsUser, triage.Corrected = &needsUser, true
	return triage, nil
}

// Router finds a host that serves a decision model (inference.Router).
type Router interface {
	Decide(ctx context.Context, request []byte) (*inference.Reply, error)
}

// Client asks a decision model for verdicts.
type Client struct {
	config config.TurnTriageConfig
	client *http.Client
	host   string // the endpoint's host
	router Router // set for the inference backend
	calls  *modelcall.Recorder
	retry  time.Duration
}

// New builds a client for cfg's backend. The inference backend uses only
// router, which records its own calls; the endpoint backend uses only calls.
func New(cfg config.TurnTriageConfig, router Router, calls *modelcall.Recorder) (*Client, error) {
	if cfg.Model == "" {
		return nil, errors.New("turn triage model is required")
	}
	if cfg.Backend == config.TurnTriageInference {
		return &Client{config: cfg, router: router}, nil
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("turn triage endpoint must be an absolute HTTP(S) URL")
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	return &Client{config: cfg, client: &http.Client{Timeout: timeout}, host: u.Host, calls: calls, retry: time.Second}, nil
}

// Judge asks the model about one turn. With the endpoint backend it retries
// rate limits, server errors and network failures; the inference router does
// its own failover.
func (c *Client) Judge(ctx context.Context, turn Turn) (Verdict, error) {
	state := map[string]string{"user_message": clip(turn.UserMessage, userHead, userTail)}
	asked, head := questions, replyHead
	if turn.Request != "" {
		state["attention_request"] = clip(turn.Request, requestHead, requestTail)
		asked, head = maps.Clone(questions), replyHeadWithRequest
		asked["redundant"] = redundantQuestion
	}
	state["final_reply"] = clip(turn.FinalReply, head, replyTail)
	body, err := json.Marshal(map[string]any{"model": c.config.Model, "state": state, "questions": asked})
	if err != nil {
		return Verdict{}, err
	}
	ctx = modelcall.WithRequest(modelcall.WithFeature(ctx, modelcall.FeatureTurnTriage))
	for attempt := 1; ; attempt++ {
		verdict, retry, err := c.ask(ctx, body)
		if err == nil || !retry || attempt == Attempts {
			return verdict, err
		}
		select {
		case <-ctx.Done():
			return Verdict{}, ctx.Err()
		case <-time.After(c.retry << (attempt - 1)):
		}
	}
}

// send posts a request and returns the response and who served it.
func (c *Client) send(ctx context.Context, body []byte) (data []byte, served string, retry bool, err error) {
	if c.router != nil {
		ctx, cancel := context.WithTimeout(ctx, c.config.Timeout)
		defer cancel()
		reply, err := c.router.Decide(ctx, body)
		var status *inference.EndpointError
		if errors.As(err, &status) {
			return nil, "", false, statusError(status.Status)
		}
		if err != nil {
			return nil, "", false, fmt.Errorf("request turn verdict: %w", err)
		}
		return reply.Body, reply.Provider, false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.config.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
	call := c.calls.Begin(ctx, modelcall.Endpoint(inference.KindDecision, c.config.Model, c.config.Endpoint, c.config.Billing, c.config.Price))
	defer func() { call.Done(modelcall.ParseReply(data), err) }()
	resp, err := c.client.Do(req)
	if err != nil {
		// A configured timeout is how long to wait in the endpoint's queue;
		// asking again would only rejoin it at the back.
		var failure *url.Error
		waited := c.config.Timeout > 0 && errors.As(err, &failure) && failure.Timeout()
		return nil, "", ctx.Err() == nil && !waited, fmt.Errorf("request turn verdict: %w", err)
	}
	defer resp.Body.Close()
	call.Response(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, "", resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, statusError(resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, "", false, fmt.Errorf("read turn verdict: %w", err)
	}
	return data, c.host, false, nil
}

// statusError leaves out the response body, which may echo the turn's text.
func statusError(status int) error {
	return fmt.Errorf("turn verdict request failed with status %d", status)
}

func (c *Client) ask(ctx context.Context, body []byte) (verdict Verdict, retry bool, err error) {
	data, served, retry, err := c.send(ctx, body)
	if err != nil {
		return Verdict{}, retry, err
	}
	var out struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Answers  struct {
			Bin struct {
				Choice        string             `json:"choice"`
				Probabilities map[string]float64 `json:"probabilities"`
			} `json:"bin"`
			Needs, Awaited, Redundant struct {
				Noul *float64 `json:"noul"`
			}
		} `json:"answers"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Verdict{}, false, fmt.Errorf("decode turn verdict: %w", err)
	}
	a := out.Answers
	if !ValidBin(a.Bin.Choice) || a.Needs.Noul == nil || a.Awaited.Noul == nil {
		return Verdict{}, false, errors.New("turn verdict response is missing an answer")
	}
	redundant := 0.0
	if a.Redundant.Noul != nil {
		redundant = *a.Redundant.Noul
	}
	// Local servers such as llama.cpp name neither the model nor a provider.
	return Verdict{Bin: a.Bin.Choice, Probabilities: a.Bin.Probabilities, Needs: *a.Needs.Noul, Awaited: *a.Awaited.Noul, Redundant: redundant,
		Model: cmp.Or(out.Model, c.config.Model), Backend: cmp.Or(out.Provider, served)}, false, nil
}

// clip keeps the start and end of text that is over its limits.
func clip(text string, head, tail limit) string {
	runes := []rune(text)
	costs := tokenCosts(runes)
	total := 0
	for _, c := range costs {
		total += c
	}
	if len(runes) <= head.runes+tail.runes && total <= head.tokens+tail.tokens {
		return text
	}
	start := 0
	for used := 0; start < min(len(runes), head.runes) && used+costs[start] <= head.tokens; start++ {
		used += costs[start]
	}
	end := len(runes)
	for used := 0; end > start && len(runes)-end < tail.runes && used+costs[end-1] <= tail.tokens; end-- {
		used += costs[end-1]
	}
	return string(runes[:start]) + "\n[...]\n" + string(runes[end:])
}

// tokenCosts estimates, on the high side, how many tokens each rune adds: one
// per four letters of a word, one per digit or punctuation mark, and more for
// symbols such as emoji. A space before a word is free.
func tokenCosts(runes []rune) []int {
	costs := make([]int, len(runes))
	word := 0 // letters so far in the current word
	for i, r := range runes {
		lower, upper := r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z'
		if !lower && !upper {
			word = 0
			switch {
			case r == ' ' && (i == 0 || runes[i-1] != ' '):
			case r < utf8.RuneSelf || unicode.IsLetter(r):
				costs[i] = 1
			default:
				costs[i] = 3
			}
			continue
		}
		if upper {
			word = 0
		}
		if word%4 == 0 {
			costs[i] = 1
		}
		word++
	}
	return costs
}
