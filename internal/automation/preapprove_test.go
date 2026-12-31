package automation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
)

const approvalScript = `/**
 * @tandem
 * name: watcher
 * schedule:
 *   cron: "every 15m"
 * tools:
 *   - name: tandem-control.quota_status
 *     reason: read usage
 */
`

type raisedCard struct {
	id, text string
	source   *agentadapter.SourceChange
	answer   chan string
}

// cardSession is one session of a daemon process: a card is up until it is
// answered, the session closes or the daemon stops.
type cardSession struct {
	cards  chan raisedCard
	closed chan struct{}
}

func (c *cardSession) RequestPermission(ctx context.Context, request agentadapter.Approval) (string, error) {
	card := raisedCard{request.ReqID, request.Title, request.Source, make(chan string, 1)}
	c.cards <- card
	select {
	case choice := <-card.answer:
		return choice, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-c.closed:
		return "", errors.New("session closed while awaiting permission")
	}
}

type approvalDaemon struct {
	*Service
	sess    *cardSession
	stop    func()
	notices chan string
}

type approvalFixture struct {
	t    *testing.T
	base *Service
	repo repository
	path string
}

func newApprovalFixture(t *testing.T) *approvalFixture {
	base, repo := testAutomationService(t)
	f := &approvalFixture{t: t, base: base, repo: repo, path: filepath.Join(repo.Root, ".tandem/scripts/watcher.ts")}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(approvalScript)
	return f
}

func (f *approvalFixture) write(source string) {
	f.t.Helper()
	if err := os.WriteFile(f.path, []byte(source), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// start runs a daemon process over the fixture's store.
func (f *approvalFixture) start(open bool, wait time.Duration) *approvalDaemon {
	f.t.Helper()
	d := &approvalDaemon{sess: &cardSession{cards: make(chan raisedCard, 4), closed: make(chan struct{})}, notices: make(chan string, 4)}
	d.Service = &Service{Store: f.base.Store, AnswerWait: func(string) time.Duration { return wait },
		Notify: func(_, text string) error { d.notices <- text; return nil },
		session: func(id string) permissionRequester {
			if !open || id != "s1" {
				return nil
			}
			return d.sess
		}}
	ctx, cancel := context.WithCancel(context.Background())
	d.stop = sync.OnceFunc(func() { cancel(); d.WaitPreapprovals() })
	f.t.Cleanup(d.stop)
	if err := d.StartPreapprovals(ctx); err != nil {
		f.t.Fatal(err)
	}
	return d
}

type outcome struct {
	result InvocationResult
	err    error
}

func (f *approvalFixture) ask(ctx context.Context, d *approvalDaemon) <-chan outcome {
	out := make(chan outcome, 1)
	go func() {
		result, err := d.Preapprove(ctx, PreapproveRequest{SessionID: "s1", WorkspaceCWD: f.repo.Root, Path: ".tandem/scripts/watcher.ts", RegisterSchedule: true})
		out <- outcome{result, err}
	}()
	return out
}

func receive[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

func (f *approvalFixture) want(d *approvalDaemon, granted bool, jobs, stored int) {
	f.t.Helper()
	has, err := f.base.Store.RepositoryHasToolGrant(f.repo.ID, "tandem-control.quota_status")
	if err != nil {
		f.t.Fatal(err)
	}
	registered, err := f.base.Store.AutomationJobs(f.repo.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	rows, err := f.base.Store.AutomationPreapprovals()
	if err != nil {
		f.t.Fatal(err)
	}
	if has != granted || len(registered) != jobs || len(rows) != stored {
		f.t.Fatalf("granted=%v jobs=%d stored=%d, want %v %d %d", has, len(registered), len(rows), granted, jobs, stored)
	}
}

func TestPreapprovalSurvivesRestart(t *testing.T) {
	restarted := func(t *testing.T) (*approvalFixture, raisedCard) {
		f := newApprovalFixture(t)
		first := f.start(true, time.Minute)
		caller := f.ask(t.Context(), first)
		card := receive(t, first.sess.cards, "card")
		first.stop()
		if got := receive(t, caller, "result"); !errors.Is(got.err, errStopping) {
			t.Fatalf("caller at shutdown got %+v", got)
		}
		f.want(first, false, 0, 1)
		return f, card
	}
	t.Run("allowed", func(t *testing.T) {
		f, before := restarted(t)
		d := f.start(true, time.Minute)
		card := receive(t, d.sess.cards, "card after restart")
		if card.id != before.id || card.text != before.text {
			t.Fatalf("card changed: %+v, was %+v", card, before)
		}
		card.answer <- "allow"
		if note := receive(t, d.notices, "notice"); !strings.Contains(note, "approved by the user") || !strings.Contains(note, "registered (job ") {
			t.Fatalf("notice = %q", note)
		}
		f.want(d, true, 1, 0)
	})
	t.Run("denied", func(t *testing.T) {
		f, _ := restarted(t)
		d := f.start(true, time.Minute)
		receive(t, d.sess.cards, "card").answer <- "deny"
		if note := receive(t, d.notices, "notice"); !strings.Contains(note, "denied") {
			t.Fatalf("notice = %q", note)
		}
		f.want(d, false, 0, 0)
	})
	t.Run("asks for what the script needs now", func(t *testing.T) {
		f, _ := restarted(t)
		f.write(strings.Replace(approvalScript, "read usage", "read limits", 1))
		d := f.start(true, time.Minute)
		if card := receive(t, d.sess.cards, "card"); !strings.Contains(card.text, "read limits") {
			t.Fatalf("card = %q", card.text)
		}
	})
	t.Run("script deleted", func(t *testing.T) {
		f, _ := restarted(t)
		if err := os.Remove(f.path); err != nil {
			t.Fatal(err)
		}
		d := f.start(true, time.Minute)
		if note := receive(t, d.notices, "notice"); !strings.Contains(note, "without a decision") {
			t.Fatalf("notice = %q", note)
		}
		f.want(d, false, 0, 0)
	})
	t.Run("session gone", func(t *testing.T) {
		f, _ := restarted(t)
		d := f.start(false, time.Minute)
		receive(t, d.notices, "notice")
		f.want(d, false, 0, 0)
	})
	t.Run("asked again joins the card", func(t *testing.T) {
		f, before := restarted(t)
		d := f.start(true, time.Minute)
		card := receive(t, d.sess.cards, "card")
		caller := f.ask(t.Context(), d)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			d.preapprovals.mu.Lock()
			joined := false
			for _, p := range d.preapprovals.pending {
				joined = p.waiting == 1
			}
			d.preapprovals.mu.Unlock()
			if joined {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("second request did not join")
			}
		}
		card.answer <- "allow"
		if got := receive(t, caller, "result"); got.err != nil || got.result.Status != "approved" || got.result.JobID == "" {
			t.Fatalf("result = %+v", got)
		}
		if card.id != before.id || len(d.sess.cards) != 0 || len(d.notices) != 0 {
			t.Fatalf("cards=%d notices=%d", len(d.sess.cards), len(d.notices))
		}
		f.want(d, true, 1, 0)
	})
}

func TestPreapprovalOutlivesItsCaller(t *testing.T) {
	t.Run("answered in time", func(t *testing.T) {
		f := newApprovalFixture(t)
		d := f.start(true, time.Minute)
		caller := f.ask(t.Context(), d)
		receive(t, d.sess.cards, "card").answer <- "allow"
		if got := receive(t, caller, "result"); got.err != nil || got.result.Status != "approved" || got.result.JobID == "" {
			t.Fatalf("result = %+v", got)
		}
		d.stop()
		if len(d.notices) != 0 {
			t.Fatal("the waiting caller's session was also told")
		}
		f.want(d, true, 1, 0)
	})
	t.Run("answered after the wait", func(t *testing.T) {
		f := newApprovalFixture(t)
		d := f.start(true, time.Millisecond)
		got := receive(t, f.ask(t.Context(), d), "result")
		if got.err != nil || got.result.Status != "pending" || got.result.ApprovalID == "" {
			t.Fatalf("result = %+v", got)
		}
		receive(t, d.sess.cards, "card").answer <- "allow"
		receive(t, d.notices, "notice")
		f.want(d, true, 1, 0)
	})
	t.Run("caller gone", func(t *testing.T) {
		f := newApprovalFixture(t)
		d := f.start(true, time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		caller := f.ask(ctx, d)
		card := receive(t, d.sess.cards, "card")
		cancel()
		receive(t, caller, "result")
		f.want(d, false, 0, 1)
		card.answer <- "allow"
		receive(t, d.notices, "notice")
		f.want(d, true, 1, 0)
	})
	t.Run("session closed", func(t *testing.T) {
		f := newApprovalFixture(t)
		d := f.start(true, time.Minute)
		caller := f.ask(t.Context(), d)
		receive(t, d.sess.cards, "card")
		close(d.sess.closed)
		if got := receive(t, caller, "result"); got.err == nil || got.result.Status != "rejected" {
			t.Fatalf("result = %+v", got)
		}
		f.want(d, false, 0, 0)
	})
}
