package messaging

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// An automation script calls the agent-facing tools with its run ID as the
// caller. A script acts for the local paddler its manifest wakes: it lists
// the directory as that paddler and sends messages from the paddler's
// endpoint, over the paddler's links. It reaches paddlers only: sessions are
// short-lived, so a script has no business addressing one. A script without
// a paddler can only read the directory.

// scriptRun reports the paddler a running automation script acts for ("" when
// none) and whether id is a running script at all.
func (s *Service) scriptRun(id string) (paddler string, ok bool) {
	if s.opts.ScriptRun == nil || id == "" {
		return "", false
	}
	slug, ok := s.opts.ScriptRun(id)
	if ok && slug != "" {
		current, err := s.st.CurrentPaddlerSlug(slug)
		if err != nil {
			slog.Warn("resolve automation paddler slug failed", "paddler", slug, "error", err)
			return "", true
		}
		if current != "" {
			slug = current
		}
	}
	return slug, ok
}

// scriptOnly rejects a tool scripts may not call.
func scriptOnly(runID string) error {
	return &Rejection{Code: ErrInvalid, Message: "automation script " + runID + " may only call messages_directory and messages_send"}
}

// scriptDirectory is messages_directory for a script run.
func (s *Service) scriptDirectory(ctx context.Context, slug, query string) []DirectoryEntry {
	var requester *Address
	if slug != "" {
		addr := s.paddlerAddress(slug)
		requester = &addr
	}
	entries := s.LocalDirectory(requester, "")
	if requester != nil {
		entries = append(entries, s.remoteDirectories(ctx, *requester)...)
		entries = append(entries, s.peerDirectory(requester.Agent)...)
	}
	names := s.hostNames()
	out := entries[:0]
	for _, e := range entries {
		e.Ref = refFor(names, e.Address)
		if matchesQuery(e, query) {
			out = append(out, e)
		}
	}
	sortEntries(out)
	return out
}

// scriptSend is messages_send for a script run acting for paddler slug.
func (s *Service) scriptSend(ctx context.Context, runID, slug, to, body, threadID string, expectsReply, progress bool) (SendResult, error) {
	log := slog.With("run_id", runID, "paddler", slug, "to", to, "thread_id", threadID, "body_bytes", len(body))
	fail := func(code, msg string) (SendResult, error) {
		log.Warn("script message not sent", "code", code, "detail", msg)
		return SendResult{}, &Rejection{Code: code, Message: msg}
	}
	if slug == "" {
		return fail(ErrInvalid, "a script sends as the local paddler it wakes (wake.agentProfile: paddler:<slug>); this one wakes none")
	}
	if expectsReply || progress {
		return fail(ErrInvalid, "a script can only send plain messages; replies reach paddler "+slug)
	}
	self := s.selfID()
	if self == "" {
		return fail(ErrHostUnreachable, "this host has no federation identity yet")
	}
	if s.Paused() {
		return fail(ErrMessagingPaused, "agent messaging is paused on this host")
	}
	if strings.TrimSpace(body) == "" {
		return fail(ErrInvalid, "body is required: put the message text in the body argument")
	}
	if len(body) > MaxBodyBytes {
		return fail(ErrInvalid, fmt.Sprintf("body exceeds %d bytes", MaxBodyBytes))
	}
	dest, err := s.scriptDest(ctx, slug, to)
	if err != nil {
		log.Warn("script message recipient unresolved", "error", err)
		return SendResult{}, err
	}
	from := s.paddlerAddress(slug)
	hop := 0
	if threadID == "" {
		threadID = newID("thr_")
	} else if known, ok, err := s.st.AgentMsgThreadHop(from.Agent, threadID); err != nil {
		log.Warn("script thread hop lookup failed", "error", err)
	} else if ok {
		hop = known + 1
	}
	env := Envelope{ID: newID("msg_"), ThreadID: threadID, Kind: KindSend, From: from, To: dest, Body: body, Hop: hop, SentAt: s.now().UTC().Format(time.RFC3339)}
	log = log.With("envelope_id", env.ID, "thread_id", threadID, "to", dest.String())
	s.noteSentHop(env, log)
	if s.opts.ScriptSending != nil {
		defer s.opts.ScriptSending(runID, env.ID)()
	}
	res := s.dispatch(ctx, env, "")
	if !res.OK() {
		return fail(res.Error, firstNonEmpty(res.Message, res.Error))
	}
	log.Info("script message sent", "status", res.Status)
	return SendResult{Ref: s.Ref(dest), ID: res.ID, ThreadID: threadID, Status: res.Status}, nil
}

// scriptDest resolves a script's recipient, which must be a paddler other
// than the one the script acts for, from the paddler's view of the directory.
func (s *Service) scriptDest(ctx context.Context, slug, to string) (Address, error) {
	to = strings.TrimSpace(to)
	kind, hostSel, agentSel, ok := parseRef(to)
	if !ok || kind != refPaddler || hostSel == "" || agentSel == "" {
		return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("%q is not a paddler reference; a script messages paddlers only, as @paddler:<host>/<slug> from messages_directory", to)}
	}
	names := s.hostNames()
	hostID, err := matchHost(names, hostSel)
	if err != nil && s.opts.LocalName != "" && strings.EqualFold(hostSel, s.opts.LocalName) {
		hostID, err = s.selfID(), nil
	}
	if err != nil {
		return Address{}, &Rejection{Code: ErrInvalid, Message: err.Error()}
	}
	if hostID == s.selfID() && agentSel == slug {
		return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("this script acts for paddler %q; it reaches its own paddler by waking it (report), not by message", slug)}
	}
	matches := matchRef(s.scriptDirectory(ctx, slug, ""), refPaddler, hostID, paddlerAgentPrefix+agentSel, agentSel)
	switch len(matches) {
	case 0:
		return Address{}, &Rejection{Code: ErrRecipientGone, Message: fmt.Sprintf("no listed paddler %q on host %q; use messages_directory to find paddlers", agentSel, hostSel)}
	case 1:
		return matches[0].Address, nil
	}
	return Address{}, &Rejection{Code: ErrInvalid, Message: fmt.Sprintf("%q is ambiguous; use one of: %s", to, candidateRefs(names, matches))}
}
