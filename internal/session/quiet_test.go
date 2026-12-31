package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/eventlog"
)

func TestQuietTurnMarksOnlyArmedExactNoReply(t *testing.T) {
	for _, tc := range []struct {
		name   string
		arm    bool
		chunks []eventlog.Event
		quiet  bool
	}{
		{name: "armed NO_REPLY", arm: true, chunks: []eventlog.Event{chunk("NO_"), chunk("REPLY\n")}, quiet: true},
		{name: "final reply after a tool call", arm: true, chunks: []eventlog.Event{chunk("Checking."), toolCall(), chunk("NO_REPLY")}, quiet: true},
		{name: "unarmed NO_REPLY", chunks: []eventlog.Event{chunk("NO_REPLY")}},
		{name: "a real reply", arm: true, chunks: []eventlog.Event{chunk("NO_REPLY, but the slot moved.")}},
		{name: "subagent text is not the reply", arm: true, chunks: []eventlog.Event{chunk("NO_REPLY"), chunkFrom("Found it", "tool-1")}, quiet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, _ := testSession(t)
			receipt, err := s.EnqueuePromptWithStart(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "inbox item"}}, nil, func(promptID string) error {
				if tc.arm && !s.ArmQuietTurn(promptID) {
					t.Error("ArmQuietTurn refused the starting prompt")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for !s.ActiveTurn() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			// A harness woken for this prompt reports idle once it has loaded.
			a.events <- statusEvent("idle")
			a.events <- statusEvent("working")
			for _, ev := range tc.chunks {
				a.events <- ev
			}
			a.events <- statusEvent("idle")
			a.gate <- struct{}{}
			if _, err := receipt.Wait(context.Background()); err != nil {
				t.Fatal(err)
			}
			var idle map[string]any
			deadline = time.Now().Add(2 * time.Second)
			for idles := 0; idles < 2 && time.Now().Before(deadline); {
				idles = 0
				history, err := s.Log.FullHistory()
				if err != nil {
					t.Fatal(err)
				}
				for _, ev := range history {
					var p map[string]any
					if ev.Event.Kind == "status" && json.Unmarshal(ev.Event.Payload, &p) == nil && p["status"] == "idle" {
						idles++
						if idles == 1 && p["quiet"] == true {
							t.Fatal("the idle before the turn was marked quiet")
						}
						idle = p
					}
				}
				time.Sleep(time.Millisecond)
			}
			if idle == nil {
				t.Fatal("no idle status recorded")
			}
			if quiet := idle["quiet"] == true; quiet != tc.quiet {
				t.Fatalf("idle status %v: quiet = %v, want %v", idle, quiet, tc.quiet)
			}
			if tc.quiet && idle["promptId"] != receipt.ID {
				t.Fatalf("quiet status names prompt %v, want %s", idle["promptId"], receipt.ID)
			}
		})
	}
}

func TestArmQuietTurnRejectsOtherPrompts(t *testing.T) {
	s, _, _ := testSession(t)
	if s.ArmQuietTurn("prompt-not-running") {
		t.Fatal("armed a prompt that is not starting")
	}
}

func TestPromptNoteSourcePrependsAgentOnlyNote(t *testing.T) {
	s, a, _ := testSession(t)
	notes := []string{"[note] remember the embassy\n\n"}
	s.AddPromptNoteSource(func(*Session) string { return "" })
	s.AddPromptNoteSource(func(*Session) string {
		if len(notes) == 0 {
			return ""
		}
		note := notes[0]
		notes = notes[1:]
		return note
	})
	for _, text := range []string{"one", "two"} {
		done := make(chan error, 1)
		go func() {
			_, err := s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}})
			done <- err
		}()
		a.gate <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(a.prompts) != 3 || a.prompts[0] != notes0 || a.prompts[1] != "one" || a.prompts[2] != "two" {
		t.Fatalf("adapter prompts = %q", a.prompts)
	}
	history, err := s.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range history {
		if strings.Contains(string(ev.Event.Payload), "remember the embassy") {
			t.Fatalf("note leaked into the transcript: %s", ev.Event.Payload)
		}
	}
}

const notes0 = "[note] remember the embassy\n\n"

func chunk(text string) eventlog.Event { return chunkFrom(text, "") }

func chunkFrom(text, parentID string) eventlog.Event {
	payload := map[string]any{"kind": "message_chunk", "text": text}
	if parentID != "" {
		payload["parentId"] = parentID
	}
	data, _ := json.Marshal(payload)
	return eventlog.Event{Kind: "message_chunk", Payload: data}
}

func toolCall() eventlog.Event {
	data, _ := json.Marshal(map[string]any{"kind": "tool_call", "toolCallId": "t1", "title": "Read"})
	return eventlog.Event{Kind: "tool_call", Payload: data}
}

func statusEvent(status string) eventlog.Event {
	data, _ := json.Marshal(map[string]any{"kind": "status", "status": status})
	return eventlog.Event{Kind: "status", Payload: data}
}

func TestSlashCommandDefersPromptNotes(t *testing.T) {
	s, a, _ := testSession(t)
	calls := 0
	s.AddPromptNoteSource(func(*Session) string { calls++; return "[note]\n\n" })
	for _, text := range []string{"/compact", "go on"} {
		done := make(chan error, 1)
		go func() {
			_, err := s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: text}})
			done <- err
		}()
		a.gate <- struct{}{}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 || len(a.prompts) != 3 || a.prompts[0] != "/compact" || a.prompts[1] != "[note]\n\n" {
		t.Fatalf("notes asked for %d times, prompts %q", calls, a.prompts)
	}
}
