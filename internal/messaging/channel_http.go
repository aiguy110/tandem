package messaging

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ChannelPath is the prefix of the API channels (a Gemini tool, a Telegram
// bridge) use to act for a user. Each request carries a channel token
// ("Bearer tch_..."), never the daemon token.
const ChannelPath = "/channel/v1/"

// ChannelAdminPath manages channel credentials with the daemon token.
const ChannelAdminPath = "/internal/channels"

// PeopleAdminPath manages people and their paddler grants with the daemon
// token.
const PeopleAdminPath = "/internal/people"

// maxChannelWait bounds a long-polling read.
const maxChannelWait = 60 * time.Second

// slowChannelRequest is how far past its requested wait a channel request
// may run before it is logged as slow.
const slowChannelRequest = 2 * time.Second

// ServeChannel serves the channel API:
//
//	GET  /channel/v1/me        the channel, its user and the agents it may message
//	POST /channel/v1/send      {"to"?, "body", "threadId"?}
//	GET  /channel/v1/messages  ?after=<seq>&thread=<id>&limit=<n>&wait=<seconds>
//	POST /channel/v1/ack       {"seq"}: move this channel's read position
//
// Without after, messages starts at the channel's read position. Messages to
// the user that are meant for another channel are left out.
func (s *Service) ServeChannel(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ch, err := s.channelFor(token)
	if err != nil {
		slog.Error("channel credential lookup failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": ErrHostUnreachable + ": credential lookup failed"})
		return
	}
	if ch == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if err := s.st.TouchMessageChannel(ch.Name); err != nil {
		slog.Warn("channel last-use update failed", "channel", ch.Name, "error", err)
	}
	op := strings.TrimPrefix(r.URL.Path, ChannelPath)
	log := slog.With("channel", ch.Name, "user", ch.Handle, "op", op)
	defer func() {
		// External channels (Gemini) give up on slow calls; record how long
		// the daemon took beyond any long-poll wait the caller asked for.
		waitSec, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		requested := min(time.Duration(max(waitSec, 0))*time.Second, maxChannelWait)
		if over := time.Since(start) - requested; over > slowChannelRequest {
			log.Warn("channel request slow", "elapsed_ms", time.Since(start).Milliseconds(), "wait_ms", requested.Milliseconds(), "client_gone", r.Context().Err() != nil)
		}
	}()
	method := map[string]string{"me": http.MethodGet, "send": http.MethodPost, "messages": http.MethodGet, "ack": http.MethodPost}[op]
	if method == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown channel operation"})
		return
	}
	if r.Method != method {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	switch op {
	case "me":
		names := s.hostNames()
		allowed := make([]string, len(ch.AllowedTo))
		for i, id := range ch.AllowedTo {
			addr := Address{Host: s.selfID(), Agent: id}
			if slug, ok := paddlerSlug(id); ok {
				addr = s.paddlerAddress(slug)
			}
			allowed[i] = refFor(names, addr)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"channel": ch.Name, "user": refFor(names, Address{Host: s.selfID(), Agent: UserEndpointID(ch.Handle)}), "allowedTo": allowed,
		})
	case "send":
		var req struct {
			To       string `json:"to"`
			Body     string `json:"body"`
			ThreadID string `json:"threadId"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrInvalid + ": invalid request body"})
			return
		}
		res, err := s.UserSend(r.Context(), ch.Handle, ch.Name, ch.AllowedTo, req.To, req.Body, req.ThreadID, nil, nil)
		if err != nil {
			writeRejection(w, err, log)
			return
		}
		writeJSON(w, http.StatusOK, res)
	case "messages":
		q := r.URL.Query()
		var after int64
		if raw := q.Get("after"); raw != "" {
			if after, err = strconv.ParseInt(raw, 10, 64); err != nil || after < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrInvalid + ": after must be a message seq"})
				return
			}
		} else if after, err = s.st.UserCursor(ch.Handle, ch.Name); err != nil {
			log.Error("channel cursor lookup failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": ErrHostUnreachable + ": cursor lookup failed"})
			return
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		waitSec, _ := strconv.Atoi(q.Get("wait"))
		wait := min(time.Duration(max(waitSec, 0))*time.Second, maxChannelWait)
		msgs, err := s.userMessages(r.Context(), ch.Handle, ch.Name, after, q.Get("thread"), limit, wait)
		if err != nil {
			if r.Context().Err() == nil {
				log.Error("channel message read failed", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": ErrHostUnreachable + ": read failed"})
			}
			return
		}
		next := after
		if len(msgs) > 0 {
			next = msgs[len(msgs)-1].Seq
		}
		writeJSON(w, http.StatusOK, map[string]any{"messages": nonNil(msgs), "next": next})
	case "ack":
		var req struct {
			Seq int64 `json:"seq"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil || req.Seq < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrInvalid + ": seq is required"})
			return
		}
		cursor, err := s.st.AdvanceUserCursor(ch.Handle, ch.Name, req.Seq)
		if err != nil {
			log.Error("channel cursor update failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": ErrHostUnreachable + ": cursor update failed"})
			return
		}
		if ch.Handle == OwnerHandle {
			s.markUserReadThrough(ch.Name, cursor, "channel_read")
		}
		writeJSON(w, http.StatusOK, map[string]int64{"cursor": cursor})
	}
}

// ServeChannelAdmin manages channel credentials (daemon token):
//
//	GET    /internal/channels              list
//	POST   /internal/channels              {"name", "user"?, "allowedTo": [...]} -> {"channel", "token"}
//	DELETE /internal/channels?name=<name>  revoke
func (s *Service) ServeChannelAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	log := slog.With("op", "channel_admin", "method", r.Method)
	switch r.Method {
	case http.MethodGet:
		list, err := s.Channels()
		if err != nil {
			log.Error("channel list failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"channels": nonNil(list)})
	case http.MethodPost:
		var req struct {
			Name      string   `json:"name"`
			User      string   `json:"user"`
			AllowedTo []string `json:"allowedTo"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrInvalid + ": invalid request body"})
			return
		}
		c, token, err := s.CreateChannel(req.Name, req.User, req.AllowedTo)
		if err != nil {
			writeRejection(w, err, log)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"channel": c, "token": token})
	case http.MethodDelete:
		ok, err := s.RevokeChannel(r.URL.Query().Get("name"))
		if err != nil {
			log.Error("channel revoke failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such channel"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// adminAuthorized checks the daemon token on an admin request and answers
// 401 when it is wrong.
func (s *Service) adminAuthorized(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Content-Type", "application/json")
	want, got := "Bearer "+s.opts.Token, r.Header.Get("Authorization")
	if s.opts.Token == "" || len(want) != len(got) || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	return true
}

// ServePeopleAdmin manages people (daemon token):
//
//	GET    /internal/people                              list
//	POST   /internal/people                              {"handle", "name"?, "paddlers": [...]} -> {"person"}; adds grants
//	DELETE /internal/people?handle=<h>&paddler=<slug>    revoke one grant
//	DELETE /internal/people?handle=<h>                   remove the person and their channels
func (s *Service) ServePeopleAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.adminAuthorized(w, r) {
		return
	}
	log := slog.With("op", "people_admin", "method", r.Method)
	switch r.Method {
	case http.MethodGet:
		list, err := s.People()
		if err != nil {
			log.Error("people list failed", "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"people": nonNil(list)})
	case http.MethodPost:
		var req struct {
			Handle   string   `json:"handle"`
			Name     string   `json:"name"`
			Paddlers []string `json:"paddlers"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrInvalid + ": invalid request body"})
			return
		}
		p, err := s.AddPerson(req.Handle, req.Name, req.Paddlers)
		if err != nil {
			writeRejection(w, err, log)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"person": p})
	case http.MethodDelete:
		handle, paddler := r.URL.Query().Get("handle"), r.URL.Query().Get("paddler")
		var (
			ok  bool
			err error
		)
		if paddler != "" {
			ok, err = s.RevokePersonPaddler(handle, paddler)
		} else {
			ok, err = s.RemovePerson(handle)
		}
		if err != nil {
			writeRejection(w, err, log)
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such person or grant"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func writeRejection(w http.ResponseWriter, err error, log *slog.Logger) {
	var rej *Rejection
	if errors.As(err, &rej) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	log.Error("channel request failed", "error", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}
