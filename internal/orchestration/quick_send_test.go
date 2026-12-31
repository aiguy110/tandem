package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
)

func TestQuickSendQueuesOnceAndRefusesUnavailablePaddlers(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.paddler("gone", "archived")
	if inserted, err := h.svc.QuickSend("visa", "qs-1", "hello", nil, nil); err != nil || !inserted {
		t.Fatalf("first send: %v %v", inserted, err)
	}
	if inserted, err := h.svc.QuickSend("visa", "qs-1", "hello", nil, nil); err != nil || inserted {
		t.Fatalf("resend: %v %v", inserted, err)
	}
	if h.wakes != 1 {
		t.Fatalf("inbox wakes = %d, want 1", h.wakes)
	}
	for _, slug := range []string{"gone", "missing", "../x"} {
		if _, err := h.svc.QuickSend(slug, "qs-"+strings.Trim(slug, "./"), "hello", nil, nil); !errors.Is(err, ErrPaddlerUnavailable) {
			t.Fatalf("send to %q: err = %v", slug, err)
		}
	}
}

func TestQuickSendIsDeliveredAsTheUsersMessage(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	adapter.setReply("NO_REPLY")
	const text = "renew my passport, see @session:local/primary"
	if _, err := h.svc.QuickSend("visa", "qs-1", text, nil, nil); err != nil {
		t.Fatal(err)
	}
	claim := h.claim(store.QuickSendKind)
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err != nil {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	h.finish(claim)
	if entries, err := h.db.PaddlerInboxEntries(t.Context(), "visa", 1); err != nil || len(entries) != 1 || entries[0].Session != "primary" {
		t.Fatalf("inbox entries = %+v, %v", entries, err)
	}
	prompts := adapter.promptTexts()
	if len(prompts) != 1 || !strings.HasPrefix(prompts[0], text) || !strings.Contains(prompts[0], "quick send") {
		t.Fatalf("prompt = %q", prompts)
	}
	history, err := sess.Log.FullHistory()
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Text          string
		Orchestration struct {
			Source, EventID string
			Lineage         lineage.Source
		}
	}
	quietIdle := false
	for _, ev := range history {
		switch ev.Event.Kind {
		case "user_message":
			if err := json.Unmarshal(ev.Event.Payload, &recorded); err != nil {
				t.Fatal(err)
			}
		case "status":
			var p struct{ Quiet bool }
			quietIdle = quietIdle || (json.Unmarshal(ev.Event.Payload, &p) == nil && p.Quiet)
		}
	}
	// The transcript shows the user's words, not the agent-only notes.
	if recorded.Text != text || recorded.Orchestration.Source != store.QuickSendKind || recorded.Orchestration.EventID != "qs-1" ||
		recorded.Orchestration.Lineage != (lineage.Source{Kind: lineage.QuickSend, MessageID: "qs-1"}) {
		t.Fatalf("recorded = %+v", recorded)
	}
	if quietIdle {
		t.Fatal("a user's quick send ended quietly")
	}
	if state, err := h.db.QuickSendState("qs-1"); err != nil || state != "done" {
		t.Fatalf("state = %q, %v", state, err)
	}
}

func TestQuickSendRemovedFromTheQueueIsDiscarded(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	started, release := make(chan struct{}), make(chan struct{})
	if _, err := sess.EnqueuePromptWithStart(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: "busy"}}, nil, func(string) error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	defer close(release)
	<-started
	if _, err := h.svc.QuickSend("visa", "qs-1", "never mind", nil, nil); err != nil {
		t.Fatal(err)
	}
	claim := h.claim(store.QuickSendKind)
	go func() {
		for len(sess.QueuedPrompts()) == 0 {
			time.Sleep(time.Millisecond)
		}
		sess.ClearPromptQueue()
	}()
	retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item)
	if retry || !errors.Is(err, store.ErrPaddlerInboxRemoved) {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	if outcome, err := h.db.FinishPaddlerInbox(context.Background(), claim, err, retry, time.Time{}); err != nil || outcome != "discarded" {
		t.Fatalf("outcome = %q, %v", outcome, err)
	}
	if state, err := h.db.QuickSendState("qs-1"); err != nil || state != "discarded" {
		t.Fatalf("state = %q, %v", state, err)
	}
	if prompts := adapter.promptTexts(); len(prompts) != 0 {
		t.Fatalf("prompts = %q", prompts)
	}
}

func TestQuickSendResolvesSpawnReferencesAtDelivery(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	adapter.setReply("ok")
	var resolvedFor string
	h.svc.opts.ResolvePromptSpawns = func(_ context.Context, target *session.Session, blocks []agentadapter.PromptBlock) ([]agentadapter.PromptBlock, func(), error) {
		resolvedFor = target.ID
		if strings.Contains(blocks[0].Text, "@new-repo-session:local/bad") {
			return nil, nil, errors.New("@new-repo-session:local/bad: unknown repository")
		}
		out := append([]agentadapter.PromptBlock(nil), blocks...)
		out[0].Text = strings.ReplaceAll(out[0].Text, "@new-repo-session:local/tandem", "@session:local/tandem-1")
		return out, nil, nil
	}
	if _, err := h.svc.QuickSend("visa", "qs-1", "brief @new-repo-session:local/tandem please", nil, nil); err != nil {
		t.Fatal(err)
	}
	claim := h.claim(store.QuickSendKind)
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err != nil {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	h.finish(claim)
	if resolvedFor != sess.ID {
		t.Fatalf("resolved for %q, want the delivering session %q", resolvedFor, sess.ID)
	}
	if prompts := adapter.promptTexts(); len(prompts) != 1 || !strings.HasPrefix(prompts[0], "brief @session:local/tandem-1 please") {
		t.Fatalf("prompt = %q", prompts)
	}

	// A reference that cannot spawn fails the send without a turn.
	if _, err := h.svc.QuickSend("visa", "qs-2", "brief @new-repo-session:local/bad", nil, nil); err != nil {
		t.Fatal(err)
	}
	claim = h.claim(store.QuickSendKind)
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err == nil || !strings.Contains(err.Error(), "unknown repository") {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	if prompts := adapter.promptTexts(); len(prompts) != 1 {
		t.Fatalf("prompts after failed spawn = %q", prompts)
	}
}

func TestQuickSendAttachmentsBecomeImagesAndWorkspaceFiles(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	adapter.image = true
	h.svc.Watch(sess)
	adapter.setReply("ok")
	files := []QuickSendAttachment{
		{Name: "scan.png", MIMEType: "image/png", UploadID: h.upload(t, "png-bytes")},
		{Name: "notes.txt", MIMEType: "text/plain", UploadID: h.upload(t, "notes")},
	}
	if _, err := h.svc.QuickSend("visa", "qs-1", "", files, nil); err != nil {
		t.Fatal(err)
	}
	// A resend after a lost ack must not disturb the admitted item's files.
	if inserted, err := h.svc.QuickSend("visa", "qs-1", "", files, nil); err != nil || inserted {
		t.Fatalf("resend: %v %v", inserted, err)
	}
	claim := h.claim(store.QuickSendKind)
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err != nil {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	h.finish(claim)
	adapter.mu.Lock()
	blocks := adapter.prompts[0]
	adapter.mu.Unlock()
	if blocks[0].Type != "image" || blocks[0].AssetID != "asset-9" || blocks[0].Name != "scan.png" {
		t.Fatalf("first block = %+v", blocks[0])
	}
	if string(h.uploads["primary/notes.txt"]) != "notes" || len(h.uploads) != 1 {
		t.Fatalf("uploads = %v", h.uploads)
	}
	if text := adapter.promptTexts()[0]; !strings.Contains(text, "saved these uploaded files: primary/notes.txt") {
		t.Fatalf("prompt = %q", text)
	}
	if _, err := os.Stat(filepath.Join(h.stagingDir, "qs-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging left behind: %v", err)
	}
}

func TestQuickSendImagesAreFilesForSessionsWithoutImageSupport(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	sess, adapter := h.session("primary", "visa")
	h.svc.Watch(sess)
	adapter.setReply("ok")
	if _, err := h.svc.QuickSend("visa", "qs-1", "look", []QuickSendAttachment{{Name: "scan.png", MIMEType: "image/png", UploadID: h.upload(t, "png")}}, nil); err != nil {
		t.Fatal(err)
	}
	claim := h.claim(store.QuickSendKind)
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), claim.Item); retry || err != nil {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	h.finish(claim)
	if string(h.uploads["primary/scan.png"]) != "png" {
		t.Fatalf("uploads = %v", h.uploads)
	}
	if text := adapter.promptTexts()[0]; !strings.HasPrefix(text, "look") || !strings.Contains(text, "primary/scan.png") {
		t.Fatalf("prompt = %q", text)
	}
}

// upload stores data as a quick-send upload and returns its id.
func (h *harness) upload(t *testing.T, data string) string {
	t.Helper()
	id := NewQuickSendUploadID()
	if _, err := h.svc.WriteQuickSendUpload(id, 0, strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestQuickSendUploadsAppendInOrder(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	id := NewQuickSendUploadID()
	if size, err := h.svc.WriteQuickSendUpload(id, 0, strings.NewReader("abc")); err != nil || size != 3 {
		t.Fatalf("first chunk: %d %v", size, err)
	}
	// A chunk that would leave a gap or overlap drops the upload.
	if _, err := h.svc.WriteQuickSendUpload(id, 5, strings.NewReader("x")); err == nil {
		t.Fatal("gap accepted")
	}
	if _, err := h.svc.WriteQuickSendUpload(id, 3, strings.NewReader("def")); err == nil {
		t.Fatal("chunk after a dropped upload accepted")
	}
	id = NewQuickSendUploadID()
	for offset, chunk := range []string{"abc", "def"} {
		if size, err := h.svc.WriteQuickSendUpload(id, int64(offset*3), strings.NewReader(chunk)); err != nil || size != int64(offset*3+3) {
			t.Fatalf("chunk %d: %d %v", offset, size, err)
		}
	}
	if _, err := h.svc.WriteQuickSendUpload(id, 0, strings.NewReader("again")); err == nil {
		t.Fatal("upload id reused")
	}
	if _, err := h.svc.QuickSend("visa", "qs-1", "", []QuickSendAttachment{{Name: "a.txt", UploadID: id}}, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(h.stagingDir, "qs-1", "0")); err != nil || string(data) != "abcdef" {
		t.Fatalf("staged = %q %v", data, err)
	}
	// The upload was consumed; a different send cannot claim it again.
	if _, err := h.svc.QuickSend("visa", "qs-2", "", []QuickSendAttachment{{Name: "a.txt", UploadID: id}}, nil); err == nil || !strings.Contains(err.Error(), "not uploaded") {
		t.Fatalf("reused upload: %v", err)
	}
}

func TestQuickSendStagingSweptOnStart(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	if _, err := h.svc.QuickSend("visa", "qs-live", "", []QuickSendAttachment{{Name: "a.txt", UploadID: h.upload(t, "a")}}, nil); err != nil {
		t.Fatal(err)
	}
	// Staging whose item is unknown and old, as after a crash before admission.
	orphan := filepath.Join(h.stagingDir, "qs-orphan")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	old := h.clock.Now().Add(-2 * staleStagingAge)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	h.newService().sweepQuickSendStaging()
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan staging kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.stagingDir, "qs-live", "0")); err != nil {
		t.Fatalf("pending item's staging removed: %v", err)
	}
}

func TestQuickSendWithSessionSettingsStartsItsOwnSession(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	h.session("primary", "visa")
	profile, browser := "prof-1", ""
	if _, err := h.svc.QuickSend("visa", "qs-1", "hi", nil, &SessionOverrides{Profile: &profile, Browser: &browser}); err != nil {
		t.Fatal(err)
	}
	if retry, err := h.svc.ConsumeInboxItem(context.Background(), h.claim(store.QuickSendKind).Item); retry || err != nil {
		t.Fatalf("consume: retry=%v err=%v", retry, err)
	}
	got := h.svc.opts.Paddlers.(*fakePaddlers).overrides
	if len(got) != 1 || got[0].Profile == nil || *got[0].Profile != profile || got[0].Browser == nil || *got[0].Browser != "" {
		t.Fatalf("overrides = %+v", got)
	}
}

func TestHeldQuickSendKeepsItsFilesUntilItIsSent(t *testing.T) {
	h := newHarness(t)
	h.paddler("visa", "active")
	files, err := h.svc.StageQuickSend("qs-held", []QuickSendAttachment{{Name: "a.txt", UploadID: h.upload(t, "a")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.AddHeldMessage(store.HeldMessage{ID: "qs-held", LocalAgent: "paddler:visa", Payload: "{}"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(h.stagingDir, "qs-held")
	old := h.clock.Now().Add(-2 * staleStagingAge)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	h.newService().sweepQuickSendStaging()
	if _, err := os.Stat(filepath.Join(dir, "0")); err != nil {
		t.Fatalf("held message's files removed: %v", err)
	}
	for _, want := range []bool{true, false} {
		if inserted, err := h.svc.QuickSendStaged("visa", "qs-held", "hi", files, nil); err != nil || inserted != want {
			t.Fatalf("admitted = %v, %v; want %v", inserted, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "0")); err != nil {
		t.Fatalf("admitted item's files removed: %v", err)
	}
}
