package telegram

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/messaging"
)

func TestTelegramFileReachesOnlyItsRecipient(t *testing.T) {
	f := newGroupFixture(t)
	f.authorize(t)
	f.say(ownerTg, 0, "🎄 @research_bot plan dinner")
	group := f.expect(t, "owner starts", messaging.OwnerHandle, testPaddler, "🎄 @research_bot plan dinner")

	pdf := messaging.File{Name: "Quote \"2027\" é.pdf", MIMEType: "application/pdf", Data: []byte("%PDF-1.7 dummy")}
	photo := messaging.File{Name: "p.jpg", MIMEType: "image/jpeg", Data: []byte("jpeg")}
	send := func(handle, thread, caption string, file messaging.File) ([]botCall, error) {
		t.Helper()
		before := len(f.api.calls)
		_, err := f.manager.SendFile(f.ctx, messaging.FilePush{Handle: handle, Slug: testPaddler, ThreadID: thread, Caption: caption, File: file})
		var sent []botCall
		for _, call := range f.api.calls[before:] {
			if call.method == "sendMessage" || call.method == "sendRichMessage" {
				t.Fatalf("a file send also sent text: %+v", call)
			}
			if call.ChatID != tienTg {
				t.Fatalf("%s went to chat %d; the file is for %d", call.method, call.ChatID, tienTg)
			}
			if strings.HasPrefix(call.method, "send") {
				sent = append(sent, call)
			}
		}
		return sent, err
	}
	refused := func(what string, err error, code string) {
		t.Helper()
		var rej *messaging.Rejection
		if !errors.As(err, &rej) || rej.Code != code || strings.Contains(err.Error(), "100:test") {
			t.Fatalf("%s: error %v; want %s without the token", what, err, code)
		}
	}

	sent, err := send("tien", "thr_quote", "Here is the quote", pdf)
	if err != nil || len(sent) != 1 || sent[0].method != "sendDocument" || sent[0].fileName != pdf.Name || sent[0].file != string(pdf.Data) || sent[0].caption != "Here is the quote" || sent[0].Topic == 0 {
		t.Fatalf("PDF: sent %+v, %v", sent, err)
	}
	topic := sent[0].Topic
	if sent, err = send("tien", "thr_quote", "And a photo", photo); err != nil || len(sent) != 1 || sent[0].method != "sendPhoto" || sent[0].Topic != topic {
		t.Fatalf("photo on the same thread: sent %+v, %v; want topic %d", sent, err, topic)
	}

	// Refusals fall back to plainer sends in the same chat.
	f.api.upload = func(call botCall) int {
		if call.method == "sendPhoto" || call.Topic != 0 {
			return http.StatusBadRequest
		}
		return 0
	}
	if sent, err = send("tien", "thr_quote", "Odd photo", photo); err != nil || len(sent) != 3 || sent[2].method != "sendDocument" || sent[2].Topic != 0 {
		t.Fatalf("refused photo: sent %+v, %v", sent, err)
	}

	for what, code := range map[string]int{"blocked": http.StatusForbidden, "refused": http.StatusBadRequest, "too large": http.StatusRequestEntityTooLarge, "broken upload": -1} {
		f.api.upload = func(botCall) int { return code }
		sent, err = send("tien", "thr_quote", "x", pdf)
		refused(what, err, messaging.ErrRecipientUnavailable)
		if code < 0 && (len(sent) != 1 || !strings.Contains(err.Error(), "may or may not have arrived")) {
			t.Fatalf("broken upload: %d sends, error %v; want one and an honest error", len(sent), err)
		}
	}
	f.api.upload = nil

	if sent, err = send("tien", group.thread, "x", pdf); len(sent) != 0 {
		t.Fatalf("a file for a group's thread was sent: %+v", sent)
	}
	refused("group thread", err, messaging.ErrInvalid)
	sent, err = send("tien", "thr_quote", strings.Repeat("🎄", 513), pdf)
	refused("long caption", err, messaging.ErrInvalid)
	sent, err = send("nobody", "thr_quote", "x", pdf)
	refused("not linked", err, messaging.ErrRecipientUnavailable)
	if _, err := f.store.RevokePersonGrant("tien", testPaddler); err != nil {
		t.Fatal(err)
	}
	if sent, err = send("tien", "thr_quote", "x", pdf); len(sent) != 0 {
		t.Fatalf("a file was sent after access was revoked: %+v", sent)
	}
	refused("revoked", err, messaging.ErrRecipientUnavailable)
}
