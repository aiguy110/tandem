package turnread

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/store"
)

type fixture struct {
	t  *testing.T
	db *store.Store
	ts int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tandem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.UpsertSession(store.Session{ID: "one", Name: "api", Spec: json.RawMessage(`{}`), CWD: "/", Status: "idle"}); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, db: db}
}

func (f *fixture) add(kind, payload string) {
	f.t.Helper()
	f.ts++
	if _, err := f.db.AppendEvent("one", kind, payload, f.ts); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) read(promptID string) Turn {
	f.t.Helper()
	turn, err := Read(f.db, "one", promptID, DefaultToolChars)
	if err != nil {
		f.t.Fatal(err)
	}
	return turn
}

// steps lists entries as type:text, or type:title/status/input/output.
func steps(turn Turn) string {
	var out []string
	for _, e := range turn.Entries {
		s := e.Type + ":" + e.Text
		if e.Type == TypeToolCall {
			s += strings.Join([]string{e.Title, e.Status, e.Input, e.Output}, "/")
		}
		if e.From != "" {
			s += "<" + e.From + " " + e.ThreadID
		}
		out = append(out, s)
	}
	return strings.Join(out, " | ")
}

func (f *fixture) check(turn Turn, ended int64, final, want string) {
	f.t.Helper()
	if turn.SessionName != "api" || turn.Ended != (ended != 0) || turn.EndedAt != ended || turn.FinalReply != final {
		f.t.Errorf("turn = %+v, want end %d, final reply %q", turn, ended, final)
	}
	if got := steps(turn); got != want {
		f.t.Errorf("entries\n got %s\nwant %s", got, want)
	}
}

func TestReadReturnsOnlyTheNamedTurn(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p1","blocks":[{"type":"text","text":"fix it"}]}`)
	f.add("status", `{"status":"idle"}`) // a stopped agent starting up
	f.add("user_message", `{"text":"fix it","blocks":[{"type":"text","text":"fix it"}]}`)
	f.add("status", `{"status":"working"}`)
	f.add("thought_chunk", `{"text":"hmm"}`)
	f.add("message_chunk", `{"text":"Look","messageId":"m1"}`)
	f.add("message_chunk", `{"text":"ing.","messageId":"m1"}`)
	f.add("tool_call", `{"id":"t1","title":"Read","status":"pending","toolKind":"read","rawInput":{"path":"a.go"}}`)
	f.add("tool_call_update", `{"id":"t1","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"par"}}]}`)
	f.add("tool_call", `{"id":"sub","title":"Child","parentToolCallId":"t1"}`)
	f.add("tool_call_update", `{"id":"sub","status":"completed"}`)
	f.add("message_chunk", `{"text":"child talk","parentToolCallId":"t1"}`)
	f.add("status", `{"status":"blocked"}`)
	f.add("status", `{"status":"working"}`)
	f.add("tool_call_update", `{"id":"t1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"package a"}},{"type":"content","content":{"type":"image","data":"QUJD"}},{"type":"diff","path":"a.go","oldText":"x","newText":"y"}]}`)
	f.add("message_chunk", `{"text":"Before steering.","messageId":"m2"}`)
	f.add("agent_message", `{"direction":"in","envelope":{"threadId":"th","from":{"name":"peer"},"body":"also b.go"}}`)
	f.add("agent_message", `{"direction":"out","envelope":{"from":{"name":"api"},"body":"ok"}}`)
	f.add("message_chunk", `{"text":"Done.","messageId":"m3"}`)
	f.add("message_chunk", `{"text":"Bye.","messageId":"m4"}`)
	f.add("status", `{"status":"idle"}`)
	ended := f.ts
	// A turn the agent starts by itself has no prompt.
	f.add("status", `{"status":"working"}`)
	f.add("message_chunk", `{"text":"Background job finished."}`)
	f.add("status", `{"status":"idle"}`)
	f.add("prompt_started", `{"promptId":"p2","blocks":[{"type":"text","text":"next"}]}`)
	f.add("user_message", `{"text":"next"}`)

	f.check(f.read("p1"), ended, "Done.\n\nBye.",
		`prompt:fix it | reply:Looking. | tool_call:Read/completed/{"path":"a.go"}/package a`+"\n[image]\n[changed a.go]"+
			` | reply:Before steering. | prompt:also b.go<peer th | reply:Done. | reply:Bye.`)
	f.check(f.read("p2"), 0, "", "prompt:next")
}

// An agent relaunched for the prompt goes idle once it is up, then works.
func TestReadWaitsForARelaunchedAgent(t *testing.T) {
	for name, starting := range map[string][]string{"working first": {`{"status":"working"}`}, "idle first": nil} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.add("prompt_started", `{"promptId":"p"}`)
			for _, status := range starting {
				f.add("status", status)
			}
			f.add("user_message", `{"text":"go"}`)
			f.add("status", `{"status":"idle"}`)
			f.check(f.read("p"), f.ts, "", "prompt:go")
			f.add("status", `{"status":"working"}`)
			f.check(f.read("p"), 0, "", "prompt:go")
			f.add("thought_chunk", `{"text":"hmm"}`)
			f.add("message_chunk", `{"text":"Done."}`)
			f.add("status", `{"status":"idle"}`)
			f.check(f.read("p"), f.ts, "Done.", "prompt:go | reply:Done.")
		})
	}
}

func TestReadKeepsAThinkingOnlyTurnApart(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p"}`)
	f.add("user_message", `{"text":"go"}`)
	f.add("thought_chunk", `{"text":"nothing to say"}`)
	f.add("status", `{"status":"idle"}`)
	ended := f.ts
	f.add("status", `{"status":"working"}`)
	f.add("message_chunk", `{"text":"Background job finished."}`)
	f.check(f.read("p"), ended, "", "prompt:go")
}

func TestReadIncludesTheVerdict(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p"}`)
	f.add("user_message", `{"text":"go"}`)
	f.add("message_chunk", `{"text":"Which one?"}`)
	f.add("status", `{"status":"idle"}`)
	if turn := f.read("p"); turn.Triage != nil {
		t.Fatalf("unjudged turn has triage %+v", turn.Triage)
	}
	const seq = 4
	if err := f.db.PutTurnVerdict(store.TurnVerdict{SessionID: "one", Seq: seq, Bin: "needs_decision", Needs: 0.9, Score: 0.8}); err != nil {
		t.Fatal(err)
	}
	check := func(bin string, score float64, needsUser bool) {
		t.Helper()
		got := f.read("p").Triage
		if got == nil || got.Bin != bin || got.Score != score || got.NeedsUser == nil || *got.NeedsUser != needsUser {
			t.Errorf("triage = %+v, want %s %v %v", got, bin, score, needsUser)
		}
	}
	check("needs_decision", 0.8, true)
	for _, c := range []struct {
		bin, rank, wantBin string
		score              float64
		needsUser          bool
	}{{"task_done", "", "task_done", 0.8, false}, {"", "higher", "needs_decision", 1, true}, {"", "lower", "needs_decision", 0, false}} {
		if err := f.db.CorrectTurnVerdict("one", seq, c.bin, c.rank, 1); err != nil {
			t.Fatal(err)
		}
		check(c.wantBin, c.score, c.needsUser)
	}
}

func TestReadTellsWhetherTheTurnCardIsOpen(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p"}`)
	f.add("user_message", `{"text":"do it"}`)
	f.add("status", `{"status":"idle"}`)
	check := func(want bool) {
		t.Helper()
		if got := f.read("p").CardOpen; got != want {
			t.Errorf("cardOpen = %v, want %v", got, want)
		}
	}
	check(false)
	if err := f.db.PutAttentionItem(store.AttentionItem{ID: "turn_complete:one", Kind: "turn_complete", Subject: "one"}); err != nil {
		t.Fatal(err)
	}
	check(true)
	// A card kept past a newer turn has the end of its own turn in its ID.
	if err := f.db.RenameAttentionItem("turn_complete:one", "turn_complete:one:3"); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := f.db.ResolveAttentionItem("turn_complete:one:3", 1, "answered"); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestReadTellsRequestsFromAnswers(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p"}`)
	f.add("agent_message", `{"direction":"in","envelope":{"threadId":"asked","from":{"name":"peer"},"body":"do it"}}`)
	if err := f.db.AddSessionRequest("one", 2, "p", lineage.Source{Kind: lineage.Message, ThreadID: "asked"}); err != nil {
		t.Fatal(err)
	}
	f.add("agent_message", `{"direction":"in","envelope":{"threadId":"own","from":{"name":"helper"},"body":"done"}}`)
	turn := f.read("p")
	if len(turn.Entries) != 2 || !turn.Entries[0].Request || turn.Entries[1].Request {
		t.Fatalf("entries = %+v, want a request and then an answer", turn.Entries)
	}
}

func TestReadFailedAndCutOffTurns(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"unreached","blocks":[{"type":"text","text":"hello"}]}`)
	f.add("status", `{"status":"error"}`)
	f.add("error", `{"message":"cannot start","promptId":"unreached"}`)
	unreached := f.ts
	f.add("prompt_started", `{"promptId":"failed","blocks":[]}`)
	f.add("user_message", `{"text":"go"}`)
	f.add("message_chunk", `{"text":"Half"}`)
	f.add("status", `{"status":"error"}`)
	failed := f.ts
	f.add("error", `{"message":"rate limit","promptId":"failed"}`)
	f.add("prompt_started", `{"promptId":"cut","blocks":[{"type":"text","text":"save memory"}]}`)
	f.add("paddler_flush", `{"kind":"paddler_flush"}`)
	f.add("tool_call", `{"id":"t"}`)
	cut := f.ts
	f.add("prompt_started", `{"promptId":"last","blocks":[]}`)

	f.check(f.read("unreached"), unreached, "", "prompt:hello | error:cannot start")
	f.check(f.read("failed"), failed, "Half", "prompt:go | reply:Half | error:rate limit")
	f.check(f.read("cut"), cut, "", "prompt:save memory | tool_call:///")

	for _, id := range [][2]string{{"one", "nope"}, {"two", "last"}} {
		if _, err := Read(f.db, id[0], id[1], 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("%v: err = %v, want ErrNotFound", id, err)
		}
	}
}

func TestReadBoundsToolText(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p"}`)
	f.add("user_message", `{"text":"go"}`)
	long, _ := json.Marshal(strings.Repeat("é", 30_000))
	for i := range 60 {
		f.add("tool_call", `{"id":"`+strconv.Itoa(i)+`","rawInput":{"path":"a"},"content":[{"type":"content","content":{"type":"text","text":`+string(long)+`}}]}`)
	}
	turn, err := Read(f.db, "one", "p", MaxToolChars)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for i, e := range turn.Entries[1:] {
		total += len(e.Input) + len(e.Output)
		if len(e.Output) > MaxToolChars || !utf8.ValidString(e.Output) || !e.Truncated {
			t.Fatalf("entry %d: %d bytes, truncated %v", i, len(e.Output), e.Truncated)
		}
	}
	last := turn.Entries[len(turn.Entries)-1]
	if total > maxToolsBytes || turn.Entries[1].Output != "" || len(last.Output) < MaxToolChars-4 || last.Input != `{"path":"a"}` {
		t.Fatalf("total %d, first %d bytes, last %d bytes, input %s", total, len(turn.Entries[1].Output), len(last.Output), last.Input)
	}
	turn, err = Read(f.db, "one", "p", 0)
	if err != nil || turn.Entries[1].Input != "" || turn.Entries[1].Output != "" || !turn.Entries[1].Truncated {
		t.Fatalf("toolChars 0: %+v, %v", turn.Entries[1], err)
	}
}

func TestHandlerServesOnlyRunningScripts(t *testing.T) {
	f := newFixture(t)
	f.add("prompt_started", `{"promptId":"p"}`)
	f.add("user_message", `{"text":"go"}`)
	h := Handler("tok", f.db, func(run string) bool { return run == "run-1" }, nil)
	for _, c := range []struct {
		token, method, body string
		status              int
	}{
		{"tok", "POST", `{"runId":"run-1","sessionId":"one","promptId":"p"}`, 200},
		{"tok", "POST", `{"runId":"run-1","sessionId":"one","promptId":"p","toolChars":0}`, 200},
		{"bad", "POST", `{"runId":"run-1","sessionId":"one","promptId":"p"}`, 401},
		{"tok", "GET", "", 405},
		{"tok", "POST", `{"runId":"one","sessionId":"one","promptId":"p"}`, 403},
		{"tok", "POST", `{"runId":"run-1","sessionId":"one"}`, 400},
		{"tok", "POST", `{"runId":"run-1","sessionId":"one","promptId":"p","toolChars":20001}`, 400},
		{"tok", "POST", `{"runId":"run-1","sessionId":"one","promptId":"p","toolChars":-1}`, 400},
		{"tok", "POST", `{"runId":"run-1","sessionId":"one","promptId":"q"}`, 404},
	} {
		req := httptest.NewRequest(c.method, Path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+c.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.status || (c.status == http.StatusOK) != strings.Contains(rec.Body.String(), `"entries":[{"type":"prompt"`) {
			t.Errorf("%s %s: %d %s, want %d", c.method, c.body, rec.Code, rec.Body, c.status)
		}
	}
}
