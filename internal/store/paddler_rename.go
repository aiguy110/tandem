package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
)

// ErrPaddlerSlugTaken reports a rename onto a slug that a registered
// (possibly archived) paddler already uses.
var ErrPaddlerSlugTaken = errors.New("a paddler with that slug is already registered")

// PaddlerRename moves a registered paddler from slug From to slug To. Home is
// the paddler's new home directory; SelfHost is this host's federation node
// ID, which qualifies the paddler's messaging endpoint in host-paired columns.
type PaddlerRename struct {
	From, To, Home, SelfHost, Actor string
}

// RenamePaddler rewrites every row keyed by a paddler's slug in one
// transaction: the registration, its threads, proposals, audit trail,
// orchestration state (inbox, timers, intents, schedules, triggers it owns or
// wakes), collections, automation wake targets, session specs and the
// "paddler:<slug>" messaging endpoint. The old slug is recorded as a former
// slug of the new one, and former slugs that pointed at the old one move to
// the new one, so every former slug resolves to the current slug.
func (s *Store) RenamePaddler(r PaddlerRename) error {
	if r.From == "" || r.To == "" || r.From == r.To {
		return fmt.Errorf("rename paddler: invalid slugs %q -> %q", r.From, r.To)
	}
	now := s.now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Declared trigger IDs are primary keys referenced (without ON UPDATE
	// CASCADE) by their pending windows and fire log; check those references
	// at commit, once parent and children carry the new ID.
	if _, err := tx.Exec(`PRAGMA defer_foreign_keys = ON`); err != nil {
		return err
	}
	var taken int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM paddlers WHERE slug = ?`, r.To).Scan(&taken); err != nil {
		return err
	}
	if taken != 0 {
		return ErrPaddlerSlugTaken
	}
	res, err := tx.Exec(`UPDATE paddlers SET slug = ?, home = ?, updatedAt = ? WHERE slug = ? AND status != 'archived'`, r.To, r.Home, now, r.From)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("rename paddler: %q is not registered or is archived", r.From)
	}
	oldEP, newEP := "paddler:"+r.From, "paddler:"+r.To
	steps := []struct {
		query string
		args  []any
	}{
		{`UPDATE paddler_threads SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE paddler_proposals SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE paddler_audit SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_paddler_inbox SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_timers SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_intents SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_intents SET match = json_set(match, '$.scope', ?) WHERE json_valid(match) AND json_extract(match, '$.scope') = ?`, []any{newEP, oldEP}},
		{`UPDATE orchestration_intent_notes SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_schedules SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		// Declared trigger IDs embed the slug (decl-<slug>-<hash>); keep their
		// pending windows and fire history attached.
		{`UPDATE orchestration_trigger_pending SET triggerId = 'decl-' || ? || substr(triggerId, length(?) + 6) WHERE triggerId IN (SELECT id FROM orchestration_triggers WHERE owner = ? AND id LIKE 'decl-' || ? || '-%')`, []any{r.To, r.From, r.From, r.From}},
		{`UPDATE orchestration_trigger_fires SET triggerId = 'decl-' || ? || substr(triggerId, length(?) + 6) WHERE triggerId IN (SELECT id FROM orchestration_triggers WHERE owner = ? AND id LIKE 'decl-' || ? || '-%')`, []any{r.To, r.From, r.From, r.From}},
		{`UPDATE orchestration_triggers SET id = 'decl-' || ? || substr(id, length(?) + 6) WHERE owner = ? AND id LIKE 'decl-' || ? || '-%'`, []any{r.To, r.From, r.From, r.From}},
		{`UPDATE orchestration_triggers SET owner = ? WHERE owner = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_triggers SET spec = json_set(spec, '$.action.slug', ?) WHERE json_valid(spec) AND json_extract(spec, '$.action.type') = 'wake_paddler' AND json_extract(spec, '$.action.slug') = ?`, []any{r.To, r.From}},
		{`UPDATE orchestration_triggers SET spec = json_set(spec, '$.match.scope', ?) WHERE json_valid(spec) AND json_extract(spec, '$.match.scope') = ?`, []any{newEP, oldEP}},
		{`UPDATE collection_docs SET owner = ? WHERE owner = ?`, []any{r.To, r.From}},
		{`UPDATE collection_settings SET owner = ? WHERE owner = ?`, []any{r.To, r.From}},
		{`UPDATE dashboard_people SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE dashboard_collections SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE dashboard_collections SET owner = ? WHERE owner = ?`, []any{r.To, r.From}},
		{`UPDATE automation_jobs SET defaultAgentProfile = ? WHERE defaultAgentProfile = ?`, []any{newEP, oldEP}},
		{`UPDATE automation_wakeups SET agentProfile = ? WHERE agentProfile = ?`, []any{newEP, oldEP}},
		{`UPDATE sessions SET spec = json_set(spec, '$.paddler.slug', ?) WHERE json_valid(spec) AND json_extract(spec, '$.paddler.slug') = ?`, []any{r.To, r.From}},
		// Endpoint columns that only ever name a local endpoint.
		{`UPDATE agent_msg_links SET toSession = ? WHERE toSession = ?`, []any{newEP, oldEP}},
		{`UPDATE peer_links SET localAgent = ? WHERE localAgent = ?`, []any{newEP, oldEP}},
		{`UPDATE held_messages SET localAgent = ? WHERE localAgent = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_inbound SET toSession = ? WHERE toSession = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_requests SET session = ? WHERE session = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_obligations SET session = ? WHERE session = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_link_requests SET session = ? WHERE session = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_settings SET sessionId = ? WHERE sessionId = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_threads SET sessionId = ? WHERE sessionId = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_session_people SET sessionId = ? WHERE sessionId = ?`, []any{newEP, oldEP}},
		{`UPDATE agent_msg_person_grants SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE telegram_bots SET paddler = ? WHERE paddler = ?`, []any{r.To, r.From}},
		{`UPDATE telegram_links SET paddler = ? WHERE paddler = ?`, []any{r.To, r.From}},
		{`UPDATE telegram_invites SET paddler = ? WHERE paddler = ?`, []any{r.To, r.From}},
		{`UPDATE telegram_topics SET paddler = ? WHERE paddler = ?`, []any{r.To, r.From}},
		{`UPDATE telegram_cards SET paddler = ? WHERE paddler = ?`, []any{r.To, r.From}},
		{`UPDATE telegram_groups SET paddler = ? WHERE paddler = ?`, []any{r.To, r.From}},
		{`UPDATE agent_msg_user_cursors SET channel = ? WHERE channel = ?`, []any{"telegram:" + r.To, "telegram:" + r.From}},
		{`UPDATE paddler_file_grants SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`UPDATE agent_msg_outbox SET envelope = json_set(envelope, '$.from.agent', ?) WHERE status = 'pending' AND json_valid(envelope) AND json_extract(envelope, '$.from.host') = ? AND json_extract(envelope, '$.from.agent') = ? AND json_extract(envelope, '$.system.event') IS NOT 'endpoint_renamed'`, []any{newEP, r.SelfHost, oldEP}},
		{`UPDATE paddler_former_slugs SET slug = ? WHERE slug = ?`, []any{r.To, r.From}},
		{`INSERT INTO paddler_former_slugs (formerSlug, slug, createdAt, renamedAt) SELECT ?, slug, createdAt, ? FROM paddlers WHERE slug = ?
ON CONFLICT(formerSlug, createdAt) DO UPDATE SET slug = excluded.slug, renamedAt = excluded.renamedAt`, []any{r.From, now, r.To}},
	}
	for _, st := range steps {
		if _, err := tx.Exec(st.query, st.args...); err != nil {
			return fmt.Errorf("rename paddler %s -> %s (%s): %w", r.From, r.To, st.query, err)
		}
	}
	if err := renameEndpointRows(tx, r.SelfHost, oldEP, newEP); err != nil {
		return fmt.Errorf("rename paddler %s -> %s: %w", r.From, r.To, err)
	}
	actor := r.Actor
	if actor == "" {
		actor = "user"
	}
	if err := appendPaddlerAudit(tx, PaddlerAudit{Slug: r.To, Actor: actor, Action: "rename", Detail: r.From + " -> " + r.To}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("paddler renamed in store", "from", r.From, "to", r.To, "home", r.Home)
	return nil
}

// RenameAgentMsgEndpoint rewrites the rows that name endpoint from on host
// to name endpoint to: links it holds here, its inbound ledger, queued
// envelopes to it, and the requests, obligations and link requests with it.
// A host that renamed one of its endpoints notifies its peers (system event
// endpoint_renamed), which call this.
func (s *Store) RenameAgentMsgEndpoint(id, host, to, name string, former []string, now int64) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO agent_msg_inbound (id, toSession, fromHost, fromAgent, kind, status, receivedAt)
VALUES (?, 'endpoint_rename', ?, ?, 'system', 'delivered', ?) ON CONFLICT(id) DO NOTHING`, id, host, to, now)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	var targets []string
	for _, from := range former {
		rows, err := tx.Query(`UPDATE agent_msg_links SET fromName = ? WHERE fromHost = ? AND fromAgent = ? RETURNING toSession`, name, host, from)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var target string
			if err := rows.Scan(&target); err != nil {
				rows.Close()
				return nil, err
			}
			targets = append(targets, target)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if err := renameEndpointRows(tx, host, from, to); err != nil {
			return nil, err
		}
	}
	return targets, tx.Commit()
}

// AgentMsgEndpointPeerHosts finds peers with durable conversation state for
// a local endpoint, even if federation does not list the peer.
func (s *Store) AgentMsgEndpointPeerHosts(self, endpoint string) (map[string]struct{}, error) {
	hosts := make(map[string]struct{})
	rows, err := s.db.Query(`SELECT fromHost FROM agent_msg_links WHERE toSession = ?1
UNION SELECT toHost FROM agent_msg_requests WHERE session = ?1 AND status = 'open' AND grantId = ''
UNION SELECT askerHost FROM agent_msg_obligations WHERE session = ?1 AND status IN ('open', 'pending') AND grantId = ''
UNION SELECT peerHost FROM agent_msg_link_requests WHERE session = ?1
UNION SELECT toHost FROM agent_msg_outbox WHERE status = 'pending' AND grantId = '' AND json_valid(envelope) AND json_extract(envelope, '$.from.agent') = ?1`, endpoint)
	if err != nil {
		return hosts, err
	}
	defer rows.Close()
	for rows.Next() {
		var host string
		if err := rows.Scan(&host); err != nil {
			return hosts, err
		}
		if host != "" && host != self {
			hosts[host] = struct{}{}
		}
	}
	return hosts, rows.Err()
}

// renameEndpointRows rewrites the host-qualified endpoint columns.
func renameEndpointRows(tx *sql.Tx, host, from, to string) error {
	for _, q := range []string{
		`UPDATE agent_msg_links SET fromAgent = ?1 WHERE fromHost = ?2 AND fromAgent = ?3`,
		`UPDATE agent_msg_inbound SET fromAgent = ?1 WHERE fromHost = ?2 AND fromAgent = ?3`,
		`UPDATE agent_msg_outbox SET toAgent = ?1, envelope = CASE WHEN json_valid(envelope) THEN json_set(envelope, '$.to.agent', ?1) ELSE envelope END WHERE toHost = ?2 AND toAgent = ?3`,
		`UPDATE agent_msg_requests SET toAgent = ?1 WHERE toHost = ?2 AND toAgent = ?3`,
		`UPDATE agent_msg_obligations SET askerAgent = ?1 WHERE askerHost = ?2 AND askerAgent = ?3`,
		`UPDATE agent_msg_link_requests SET peerAgent = ?1 WHERE peerHost = ?2 AND peerAgent = ?3`,
	} {
		if _, err := tx.Exec(q, to, host, from); err != nil {
			return fmt.Errorf("rename messaging endpoint (%s): %w", q, err)
		}
	}
	return nil
}

// CurrentPaddlerSlug resolves a slug a paddler was renamed from to the
// paddler's current slug. It reports "" when slug is itself registered (a
// later registration takes precedence over a former slug) or was never
// renamed.
func (s *Store) CurrentPaddlerSlug(slug string) (string, error) {
	var current string
	err := s.db.QueryRow(`SELECT f.slug FROM paddler_former_slugs f
WHERE f.formerSlug = ? AND NOT EXISTS (SELECT 1 FROM paddlers p WHERE p.slug = f.formerSlug)
ORDER BY f.renamedAt DESC, f.createdAt DESC LIMIT 1`, slug).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return current, err
}

// FormerPaddlerSlugs lists the slugs a paddler was renamed from, oldest
// rename first.
func (s *Store) FormerPaddlerSlugs(slug string) ([]string, error) {
	rows, err := s.db.Query(`SELECT f.formerSlug FROM paddler_former_slugs f JOIN paddlers p ON p.slug = f.slug AND p.createdAt = f.createdAt
WHERE f.slug = ? AND f.formerSlug != f.slug ORDER BY f.renamedAt, f.formerSlug`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// PaddlerByRef looks up a registration, preferring a current slug to an old
// one. Authorization checks should continue to use the exact-slug Paddler.
func (s *Store) PaddlerByRef(slug string) (*Paddler, error) {
	row, err := s.Paddler(slug)
	if err != nil || row != nil {
		return row, err
	}
	current, err := s.CurrentPaddlerSlug(slug)
	if err != nil || current == "" {
		return nil, err
	}
	return s.Paddler(current)
}
