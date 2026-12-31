package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
)

// introductionTimeout bounds one introduction, including the wait of two hosts
// for a relay. The prompt that asked for it does not wait that long.
const introductionTimeout = 60 * time.Second

type introduction struct {
	to  Address
	err error
}

// needsIntroduction reports whether one of two other hosts is paired with this
// one: outside its fleet tree, they may have no path to each other.
func needsIntroduction(a, b federation.Host) bool {
	return a.Link == federation.LinkIroh || b.Link == federation.LinkIroh
}

// introducible reports why this host may not introduce agents on h, if so.
func introducible(h federation.Host) error {
	if level, err := federation.ParseLevel(h.Access); err != nil || level < federation.LevelOperate {
		return fmt.Errorf("linking them needs operate access to %s, and this host has %s", hostLabel(h), firstNonEmpty(h.Access, "none"))
	}
	return nil
}

// unresolvedIntroduction explains why ref, which did not resolve, could not be
// introduced to an agent on target. It is nil when ref names no host that
// needs an introduction: the prompted agent's host handles those mentions.
func unresolvedIntroduction(hosts map[string]federation.Host, target federation.Host, ref string) error {
	_, hostSel, _, ok := parseRef(ref)
	if !ok || hostSel == "" {
		return nil
	}
	var named []federation.Host
	for _, h := range hosts {
		if h.Local || h.NodeID == "" || h.NodeID == target.NodeID {
			continue
		}
		if strings.EqualFold(h.NodeID, hostSel) {
			named = []federation.Host{h}
			break
		}
		if strings.EqualFold(h.Name, hostSel) {
			named = append(named, h)
		}
	}
	if len(named) != 1 || !needsIntroduction(target, named[0]) {
		return nil
	}
	h := named[0]
	if h.Status != "connected" {
		return fmt.Errorf("%s is not connected", hostLabel(h))
	}
	if err := introducible(h); err != nil {
		return err
	}
	return fmt.Errorf("%s did not list that agent; it may be closed, or the host may be unreachable", hostLabel(h))
}

// startIntroduction links prompted and dest, on two other hosts, in the
// background: the link is of use even after the prompt was relayed.
func (s *Service) startIntroduction(on, with federation.Host, prompted, dest Address, log *slog.Logger) <-chan introduction {
	done := make(chan introduction, 1)
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, introductionTimeout)
		defer cancel()
		started := time.Now()
		to, err := s.introduce(ctx, on, with, prompted, dest, log)
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.New("a host did not answer in time")
		}
		if err != nil {
			log.Warn("introduction failed", "from", prompted.String(), "to", dest.String(), "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
		} else {
			log.Info("introduction done", "from", prompted.String(), "to", to.String(), "elapsed_ms", time.Since(started).Milliseconds())
		}
		done <- introduction{to, err}
	}()
	return done
}

// introduce links prompted (on host on) and dest (on host with), which may
// have no link to each other: one host makes an invite and the other redeems
// it, so messages then travel directly between them (docs/federation.md,
// "Introductions"). A repeated introduction renews the link. It returns the
// address dest is linked as.
func (s *Service) introduce(ctx context.Context, on, with federation.Host, prompted, dest Address, log *slog.Logger) (Address, error) {
	for _, h := range []federation.Host{on, with} {
		if err := introducible(h); err != nil {
			return Address{}, err
		}
	}
	// Two mentions of the same agents must not make two links.
	pair := []string{prompted.Host, dest.Host}
	if pair[0] > pair[1] {
		pair[0], pair[1] = pair[1], pair[0]
	}
	lock := s.lockFor("introduce " + pair[0] + " " + pair[1])
	lock.Lock()
	defer lock.Unlock()

	// Only its own host knows whether dest speaks for a paddler.
	endpoint, _, err := s.remoteLinks(ctx, dest)
	if err != nil {
		return Address{}, fmt.Errorf("%s: %w", hostLabel(with), err)
	}
	if endpoint.Agent == "" {
		endpoint = dest
	}
	gone := ""
	for range 3 {
		made, err := s.askIntroduction(ctx, on, map[string]any{"t": "introduction_create", "sessionId": prompted.Agent, "to": endpoint, "inviteId": gone})
		if err != nil {
			return Address{}, err
		}
		accepted := introductionReply{Fleet: made.Fleet}
		if !made.Fleet {
			accepted, err = s.askIntroduction(ctx, with, map[string]any{"t": "introduction_accept", "sessionId": dest.Agent, "to": made.Agent, "inviteId": made.InviteID, "ticket": made.Ticket})
			if err != nil {
				return Address{}, err
			}
		}
		switch {
		case accepted.Fleet:
			log.Info("introduced hosts already federate; linking there", "on", prompted.Host, "with", dest.Host)
			return dest, s.linkRelayed(ctx, prompted, dest, SourceMention, log)
		case accepted.Unknown:
			// The link ended on that host only; have a new one made.
			gone = made.InviteID
		default:
			log.Info("agents introduced", "grant", made.InviteID, "new", made.Ticket != "", "from", made.Agent.String(), "to", endpoint.String())
			return endpoint, nil
		}
	}
	return Address{}, errors.New("the two hosts do not agree on a link")
}

// introductionReply is invites.Introduction as the other host sends it.
type introductionReply struct {
	Agent    Address `json:"agent"`
	Fleet    bool    `json:"fleet"`
	InviteID string  `json:"inviteId"`
	Ticket   string  `json:"ticket"`
	Unknown  bool    `json:"unknown"`
}

func (s *Service) askIntroduction(ctx context.Context, h federation.Host, payload map[string]any) (introductionReply, error) {
	// Not CallTimeout: the host may wait for a relay and for the other host.
	raw, denied, err := s.callHost(ctx, h.NodeID, payload)
	if err != nil {
		return introductionReply{}, fmt.Errorf("%s: %w", hostLabel(h), err)
	}
	if denied != nil {
		// Access was checked, so its Tandem does not know the command.
		log := slog.With("host_id", h.NodeID, "type", payload["t"])
		log.Warn("introduction command denied", "error", denied.Message)
		return introductionReply{}, fmt.Errorf("%s refused; update Tandem there, or check this host's access to it", hostLabel(h))
	}
	var reply struct {
		T            string            `json:"t"`
		Error        string            `json:"error"`
		Introduction introductionReply `json:"introduction"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return introductionReply{}, fmt.Errorf("%s sent an unreadable answer: %w", hostLabel(h), err)
	}
	if reply.Error != "" || reply.T != payload["t"] {
		return introductionReply{}, fmt.Errorf("%s: %s", hostLabel(h), firstNonEmpty(reply.Error, "unexpected response "+reply.T))
	}
	return reply.Introduction, nil
}

func hostLabel(h federation.Host) string { return firstNonEmpty(h.Name, h.NodeID) }
