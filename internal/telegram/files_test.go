package telegram

import (
	"encoding/json"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/messaging"
)

func photo(id int64, group, caption string) Update {
	return Update{UpdateID: id, Message: &Message{
		MessageID: id, From: &User{ID: cardOwner}, Chat: Chat{ID: cardOwner, Type: "private"}, Caption: caption, MediaGroupID: group,
		Photo: []File{{FileID: "small"}, {FileID: "large", FileSize: 10}},
	}}
}

func TestTelegramPhotoReachesPaddler(t *testing.T) {
	f, sent, _ := cardFixture(t, true, map[string]*attention.Item{})
	f.manager.handleUpdate(f.ctx, f.client, f.bot, photo(5, "", "what is this?"))
	want := []messaging.File{{Name: "photo-5.jpg", MIMEType: "image/jpeg", Data: []byte("data of large")}}
	if len(*sent) != 1 || (*sent)[0].body != "what is this?" || !reflect.DeepEqual((*sent)[0].files, want) {
		t.Fatalf("forwarded %+v", *sent)
	}
	// No caption, and a document rather than a photo.
	u := photo(6, "", "")
	u.Message.Photo, u.Message.Document = nil, &File{FileID: "doc", FileName: "a.pdf", MIMEType: "application/pdf"}
	f.manager.handleUpdate(f.ctx, f.client, f.bot, u)
	if got := (*sent)[1]; got.body != "" || len(got.files) != 1 || got.files[0].Name != "a.pdf" {
		t.Fatalf("forwarded %+v", got)
	}
	if echo := f.api.lastSent(t); !strings.Contains(echo.Text, "a.pdf") {
		t.Fatalf("topic opened with %+v", echo)
	}
}

func TestTelegramRefusesWhatItCannotCarry(t *testing.T) {
	f, sent, _ := cardFixture(t, false, map[string]*attention.Item{})
	big := photo(5, "", "see video")
	big.Message.Photo, big.Message.Video = nil, &File{FileID: "v", FileSize: maxFileBytes + 1}
	f.manager.handleUpdate(f.ctx, f.client, f.bot, big)
	if reply := f.api.lastSent(t); !strings.Contains(reply.Text, "20 MB") {
		t.Fatalf("reply %+v", reply)
	}
	sticker := photo(6, "", "")
	sticker.Message.Photo, sticker.Message.Sticker = nil, []byte("{}")
	f.manager.handleUpdate(f.ctx, f.client, f.bot, sticker)
	if reply := f.api.lastSent(t); !strings.Contains(reply.Text, "Only text and files") || len(*sent) != 0 {
		t.Fatalf("reply %+v, forwarded %+v", reply, *sent)
	}
}

func TestTelegramNoticesGetNoReply(t *testing.T) {
	f, sent, _ := cardFixture(t, true, map[string]*attention.Item{})
	var u Update
	if err := json.Unmarshal([]byte(`{"update_id":5,"message":{"message_id":5,"from":{"id":1},"chat":{"id":1,"type":"private"},
		"message_thread_id":5,"is_topic_message":true,"forum_topic_created":{"name":"just checking if...","icon_color":1}}}`), &u); err != nil {
		t.Fatal(err)
	}
	u.Message.From.ID, u.Message.Chat.ID = cardOwner, cardOwner
	calls := len(f.api.calls)
	f.manager.handleUpdate(f.ctx, f.client, f.bot, u)
	if len(f.api.calls) != calls || len(*sent) != 0 {
		t.Fatalf("notice answered: %+v, forwarded %+v", f.api.calls[calls:], *sent)
	}
}

func TestTelegramAlbumIsOneMessage(t *testing.T) {
	f, sent, _ := cardFixture(t, true, map[string]*attention.Item{})
	first := []Update{photo(5, "", "before"), photo(6, "g", "")}
	all := []Update{first[0], first[1], photo(7, "g", "both"), photo(8, "g", "")}
	f.api.updates = [][]Update{all, all}
	ups := mergeAlbums(completeAlbum(f.ctx, f.client, 5, first, time.Millisecond, slog.Default()))
	if len(ups) != 2 || ups[1].UpdateID != 8 {
		t.Fatalf("updates %+v", ups)
	}
	for _, u := range ups {
		f.manager.handleUpdate(f.ctx, f.client, f.bot, u)
	}
	if len(*sent) != 2 || (*sent)[1].body != "both" || len((*sent)[1].files) != 3 || (*sent)[1].files[2].Name != "photo-8.jpg" {
		t.Fatalf("forwarded %+v", *sent)
	}
}

func TestTelegramPhotoAnswersTextQuestion(t *testing.T) {
	item := request("q", "session-1", "Screenshot?", "", attention.Question{ID: "shot", Type: attention.QuestionText, Prompt: "What do you see?"})
	f, sent, submitted := cardFixture(t, false, map[string]*attention.Item{"q": item})
	f.manager.opts.SaveUpload = func(session, name string, data []byte) (string, error) {
		return "/up/" + session + "/" + name, nil
	}
	f.manager.handleCard(f.ctx, *item)
	u := photo(50, "", "this")
	u.Message.ReplyTo = &Message{MessageID: f.api.lastSent(t).messageID}
	f.manager.handleUpdate(f.ctx, f.client, f.bot, u)
	if len(*sent) != 0 || len(*submitted) != 1 {
		t.Fatalf("submitted %+v, forwarded %+v", *submitted, *sent)
	}
	if got := (*submitted)[0][0].Text; !strings.HasPrefix(got, "this\n\n") || !strings.Contains(got, "/up/session-1/photo-50.jpg") {
		t.Fatalf("answer %q", got)
	}
}
