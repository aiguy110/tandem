package modelcall

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

// maxEventBytes bounds the event a stream's reader holds to look for usage.
const maxEventBytes = 64 << 10

// Reply is the part of an OpenAI-style response that says what a call used.
// Embed it in a response struct to read it along with the answer. Its fields
// stay raw, so an odd value never makes a usable response fail to decode.
type Reply struct {
	ID    json.RawMessage `json:"id"`
	Model json.RawMessage `json:"model"`
	Usage json.RawMessage `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// ParseReply reads a complete response body.
func ParseReply(body []byte) Reply {
	var r Reply
	_ = json.Unmarshal(body, &r)
	return r
}

func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

func text(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return clip(s)
}

// fill copies what the reply reports into row.
func (r Reply) fill(row *store.InferenceCall) {
	if row.ServedModel == "" {
		row.ServedModel = text(r.Model)
	}
	if row.ServedOn != "" {
		return // the serving host records the rest
	}
	row.ResponseID = text(r.ID)
	// Some endpoints report a failure in a 200 response.
	if row.Outcome == store.InferenceOK && present(r.Error) {
		row.Outcome = "error"
	}
	var u struct {
		Prompt        *int64 `json:"prompt_tokens"`
		Completion    *int64 `json:"completion_tokens"`
		Input         *int64 `json:"input_tokens"`
		Output        *int64 `json:"output_tokens"`
		PromptDetails struct {
			Cached     *int64 `json:"cached_tokens"`
			CacheWrite *int64 `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails struct {
			Reasoning *int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		Cost json.RawMessage `json:"cost"`
	}
	if !present(r.Usage) {
		return
	}
	err := json.Unmarshal(r.Usage, &u)
	var cost *float64
	if json.Unmarshal(u.Cost, &cost) == nil && cost != nil && *cost >= 0 {
		row.CostUSD, row.CostSource = cost, "reported"
		if row.Billing == "" && *cost > 0 {
			row.Billing = config.BillingPayPerUse
		}
	}
	if err != nil {
		return // unrecognized token counts don't invalidate a reported charge
	}

	input, output := u.Prompt, u.Completion
	if input == nil && output == nil {
		input, output = u.Input, u.Output
	}
	in, out := value(input), value(output)
	read, write := value(u.PromptDetails.Cached), value(u.PromptDetails.CacheWrite)
	// Endpoints that don't count tokens may send zeros. Reject impossible
	// partitions rather than using them to estimate a charge.
	if (in == 0 && out == 0) || out < 0 || read < 0 || write < 0 || in < read || in-read < write {
		return
	}
	row.CacheReadTokens, row.CacheWriteTokens = u.PromptDetails.Cached, u.PromptDetails.CacheWrite
	if input != nil {
		uncached := in - read - write
		row.InputTokens = &uncached
	}
	row.OutputTokens, row.ReasoningTokens = output, u.CompletionDetails.Reasoning
}

func value(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

// Stream passes an event stream through unchanged, reading what the call used
// from its events as they go by. The call finishes when the stream does.
func (c *Call) Stream(body io.ReadCloser) io.ReadCloser {
	if c == nil {
		return body
	}
	return &streamReader{call: c, body: body}
}

type streamReader struct {
	call  *Call
	body  io.ReadCloser
	reply Reply
	line  []byte // the start of a line whose end has not arrived
	skip  bool   // the current line is too long to be a usage event
	seen  bool   // an event was read
	done  bool   // the stream said it was complete
}

func (s *streamReader) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	s.scan(p[:n])
	if err != nil {
		if !s.skip {
			s.event(s.line)
		}
		if err == io.EOF || s.done {
			s.call.Done(s.reply, nil)
		} else {
			s.call.Done(s.reply, err)
		}
	}
	return n, err
}

// Close ends the stream. Closed before its end, it was given up on.
func (s *streamReader) Close() error {
	err := s.body.Close()
	if s.done {
		s.call.Done(s.reply, nil)
	} else {
		s.call.Done(s.reply, context.Canceled)
	}
	return err
}

func (s *streamReader) scan(p []byte) {
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		part := p
		if end >= 0 {
			part = p[:end]
		}
		if s.skip = s.skip || len(s.line)+len(part) > maxEventBytes; s.skip {
			s.line = s.line[:0]
		}
		if end < 0 {
			if !s.skip {
				s.line = append(s.line, part...)
			}
			return
		}
		switch {
		case s.skip:
		case len(s.line) == 0:
			s.event(part)
		default:
			s.event(append(s.line, part...))
		}
		s.line, s.skip = s.line[:0], false
		p = p[end+1:]
	}
}

// event reads one line of the stream. Only the first event and those that may
// hold usage or an error are decoded: quotes inside generated text are escaped,
// so it can't look like either key.
func (s *streamReader) event(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if string(data) == "[DONE]" {
		s.done = true
		return
	}
	if s.seen && !bytes.Contains(data, []byte(`"usage"`)) && !bytes.Contains(data, []byte(`"error"`)) {
		return
	}
	s.seen = true
	r := ParseReply(data)
	for _, field := range []struct{ to, from *json.RawMessage }{
		{&s.reply.ID, &r.ID}, {&s.reply.Model, &r.Model}, {&s.reply.Usage, &r.Usage}, {&s.reply.Error, &r.Error},
	} {
		if present(*field.from) {
			*field.to = *field.from
		}
	}
}
