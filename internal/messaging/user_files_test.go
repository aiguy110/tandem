package messaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUserFilesReachThePaddlersSession(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{})
	ids := setupPaddler(h)
	sess, ad := h.addSession("primary", "primary")
	ad.autoEnd = true
	ids.primary(sess)
	send := func(files ...File) UserSendResult {
		t.Helper()
		res, err := h.svc.UserSend(context.Background(), OwnerHandle, "telegram:x", []string{paddlerTestID}, "", "", "", nil, files)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := send(File{Name: "notes.txt", MIMEType: "text/plain", Data: []byte("abc")})
	staged := filepath.Join(h.filesDir, res.ID)
	if data, err := os.ReadFile(filepath.Join(staged, "0")); err != nil || string(data) != "abc" {
		t.Fatalf("staged %q, %v", data, err)
	}
	// Waiting files survive a restart; leftovers do not.
	orphan := filepath.Join(h.filesDir, "msg_orphan")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	h.restart(nil)
	h.svc.SetPaddlers(ids)
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan kept: %v", err)
	}
	startMessageInbox(h)
	waitPaddlerInboxEmpty(h)
	if got := strings.Join(ad.promptTexts(), "\n"); !strings.Contains(got, "1 attached file(s): notes.txt") || !strings.Contains(got, "/uploads/primary/notes.txt=abc") {
		t.Fatalf("prompt:\n%s", got)
	}
	eventually(t, "staged files to be removed", func() bool { _, err := os.Stat(staged); return os.IsNotExist(err) })

	if _, err := h.svc.UserSend(context.Background(), OwnerHandle, "c", []string{"primary"}, "", "hi", "", nil, []File{{Name: "x"}}); rejectionCode(err) != ErrInvalid {
		t.Fatalf("files to a session: %v", err)
	}
}

func TestAttachmentsOnlyComeFromThisHostsPeople(t *testing.T) {
	h := newTestHost(t, "hostA", hostOpts{acceptPeople: []string{"*/*"}})
	ids := setupPaddler(h)
	sess, ad := h.addSession("primary", "primary")
	ad.autoEnd = true
	ids.primary(sess)
	h.link(Address{Host: "hostB", Agent: UserEndpointID(OwnerHandle)}, paddlerTestID)
	env := Envelope{ID: "../../etc", ThreadID: "thr", Kind: KindSend, From: Address{Host: "hostB", Agent: UserEndpointID(OwnerHandle)},
		To: Address{Host: "hostA", Agent: paddlerTestID}, Body: "hi", Attachments: []Attachment{{Name: "passwd"}}}
	if res := h.svc.Deliver(context.Background(), "hostB", env); !res.OK() {
		t.Fatalf("deliver: %+v", res)
	}
	startMessageInbox(h)
	waitPaddlerInboxEmpty(h)
	if got := strings.Join(ad.promptTexts(), "\n"); !strings.Contains(got, "hi") || strings.Contains(got, "attached") || strings.Contains(got, "passwd") {
		t.Fatalf("prompt:\n%s", got)
	}
}
