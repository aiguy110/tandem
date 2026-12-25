package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/messaging"
)

// maxFileBytes is the largest file Telegram lets a bot download.
const maxFileBytes = 20 << 20

// albumWait is how long to wait for the rest of an album: Telegram sends
// each of its files as a message of its own.
const albumWait = time.Second

// File describes a file in a message. Photo sizes have no name or type.
type File struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
}

// normalize makes a media message read like a text message.
func (m *Message) normalize() {
	if m.Text == "" {
		m.Text, m.Entities = m.Caption, m.CaptionEntities
	}
}

// unsupported reports content a person sent that the bridge does not carry.
// Telegram's own notices (topic created, message pinned) are empty messages
// too, and are not that.
func (m Message) unsupported() bool {
	return len(m.Sticker)+len(m.Location)+len(m.Contact)+len(m.Poll)+len(m.Dice) > 0
}

// files lists the message's files, those of the rest of its album included.
func (m Message) files() []File {
	var out []File
	add := func(f *File, kind, ext, mime string) {
		if f == nil {
			return
		}
		file := *f
		if file.FileName == "" {
			file.FileName = fmt.Sprintf("%s-%d%s", kind, m.MessageID, ext)
		}
		if file.MIMEType == "" {
			file.MIMEType = mime
		}
		out = append(out, file)
	}
	if n := len(m.Photo); n > 0 {
		add(&m.Photo[n-1], "photo", ".jpg", "image/jpeg") // the largest size
	}
	add(m.Document, "document", "", "application/octet-stream")
	add(m.Video, "video", ".mp4", "video/mp4")
	add(m.VideoNote, "video", ".mp4", "video/mp4")
	add(m.Audio, "audio", ".mp3", "audio/mpeg")
	add(m.Voice, "voice", ".ogg", "audio/ogg")
	for _, part := range m.album {
		out = append(out, part.files()...)
	}
	return out
}

func inAlbum(a, b Update) bool {
	return a.Message != nil && b.Message != nil && a.Message.MediaGroupID != "" &&
		a.Message.MediaGroupID == b.Message.MediaGroupID && a.Message.Chat.ID == b.Message.Chat.ID
}

// mergeAlbums turns each album into one update with the album's caption. It
// carries the last part's ID, so the parts are acknowledged together.
func mergeAlbums(ups []Update) []Update {
	var out []Update
	for _, u := range ups {
		if len(out) == 0 || !inAlbum(out[len(out)-1], u) {
			out = append(out, u)
			continue
		}
		last := &out[len(out)-1]
		msg := *last.Message
		if msg.Caption == "" {
			msg.Caption, msg.CaptionEntities = u.Message.Caption, u.Message.CaptionEntities
		}
		msg.album = append(msg.album, *u.Message)
		last.Message, last.UpdateID = &msg, u.UpdateID
	}
	return out
}

// completeAlbum refetches ups while its last album may still be growing.
// Nothing is acknowledged, so a failure loses no update.
func completeAlbum(ctx context.Context, c *Client, offset int64, ups []Update, wait time.Duration, log *slog.Logger) []Update {
	for range 5 {
		if n := len(ups); n == 0 || ups[n-1].Message == nil || ups[n-1].Message.MediaGroupID == "" || !sleepCtx(ctx, wait) {
			return ups
		}
		more, err := c.GetUpdates(ctx, offset, 0)
		if err != nil {
			log.Warn("telegram album refetch failed; using the parts received", "error", err)
			return ups
		}
		if len(more) <= len(ups) {
			return ups
		}
		ups = more
	}
	return ups
}

// download fetches a message's files, or says why it can't in words for the
// sender.
func download(ctx context.Context, c *Client, files []File, log *slog.Logger) ([]messaging.File, string) {
	for _, f := range files {
		if f.FileSize > maxFileBytes {
			log.Info("telegram file too large", "size", f.FileSize)
			return nil, fmt.Sprintf("Not delivered: %s is over 20 MB, the most Telegram lets a bot download.", f.FileName)
		}
	}
	var out []messaging.File
	total := 0
	for _, f := range files {
		data, err := c.Download(ctx, f.FileID)
		if err != nil {
			log.Warn("telegram file download failed", "size", f.FileSize, "mime", f.MIMEType, "error", err)
			return nil, fmt.Sprintf("Not delivered: Tandem could not download %s from Telegram. Try again.", f.FileName)
		}
		total += len(data)
		out = append(out, messaging.File{Name: f.FileName, MIMEType: f.MIMEType, Data: data})
	}
	if len(out) > 0 {
		log.Info("telegram files downloaded", "files", len(out), "bytes", total)
	}
	return out, ""
}

// Download returns the contents of a file sent to the bot.
func (c *Client) Download(ctx context.Context, fileID string) ([]byte, error) {
	var file struct {
		FilePath string `json:"file_path"`
	}
	if err := c.call(ctx, "getFile", map[string]any{"file_id": fileID}, &file); err != nil {
		return nil, err
	}
	if file.FilePath == "" {
		return nil, errors.New("telegram getFile: no file path")
	}
	// Errors must not carry the URL: it contains the token.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/file/bot"+c.token+"/"+file.FilePath, nil)
	if err != nil {
		return nil, errors.New("telegram file download: build request failed")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("telegram file download: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram file download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return nil, errors.New("telegram file download: connection lost")
	}
	if len(data) > maxFileBytes {
		return nil, errors.New("telegram file download: file is over the size limit")
	}
	return data, nil
}

// fileNames lists files for people.
func fileNames(files []messaging.File) string {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	return strings.Join(names, ", ")
}
