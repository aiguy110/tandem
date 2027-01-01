package messaging

import (
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/store"
)

// People (docs/agent-messaging.md, "People"). A person other than the owner
// may message the paddlers they are granted through a channel. Everything a
// person's words reach acts for them: the session that receives the message
// and its thread record the person, and every message those send carries a
// people tag ("<hostId>/<handle>"). A receiving host rejects a message
// carrying a person it has not authorized; being in a thread with an
// authorized person grants nothing.

// PersonInfo is a person as the admin API and CLI show them.
type PersonInfo struct {
	Handle    string   `json:"handle"`
	Name      string   `json:"name,omitempty"`
	Paddlers  []string `json:"paddlers" ts:"nonnull"` // slugs of those they may message
	CreatedAt string   `json:"createdAt"`
}

func personInfo(p store.Person) PersonInfo {
	return PersonInfo{Handle: p.Handle, Name: p.Name, Paddlers: nonNil(p.Paddlers), CreatedAt: time.UnixMilli(p.CreatedAt).UTC().Format(time.RFC3339)}
}

// personTag is the people tag of handle on host.
func personTag(host, handle string) string { return host + "/" + handle }

// AddPerson adds a person (or renames one, when name is set) and grants the
// listed paddlers ("<slug>", "paddler:<slug>" or "@paddler:<host>/<slug>").
func (s *Service) AddPerson(handle, name string, paddlers []string) (PersonInfo, error) {
	if handle == OwnerHandle || !ValidUserHandle(handle) {
		return PersonInfo{}, &Rejection{Code: ErrInvalid, Message: "a person's handle uses letters, digits, '.', '_' and '-', starts with a letter or digit, and is not " + OwnerHandle}
	}
	slugs := make([]string, 0, len(paddlers))
	for _, ref := range paddlers {
		slug, err := s.localPaddler(ref)
		if err != nil {
			return PersonInfo{}, &Rejection{Code: ErrInvalid, Message: err.Error()}
		}
		slugs = append(slugs, slug)
	}
	if err := s.st.UpsertPerson(handle, strings.TrimSpace(name), slugs); err != nil {
		return PersonInfo{}, err
	}
	p, err := s.st.PersonByHandle(handle)
	if err != nil || p == nil {
		return PersonInfo{}, fmt.Errorf("read back person %s: %w", handle, err)
	}
	slog.Info("person saved", "user", handle, "granted", strings.Join(slugs, ","), "paddlers", strings.Join(p.Paddlers, ","))
	return personInfo(*p), nil
}

// RevokePersonPaddler withdraws a person's grant to one paddler.
func (s *Service) RevokePersonPaddler(handle, paddler string) (bool, error) {
	slug, err := s.localPaddler(paddler)
	if err != nil {
		return false, &Rejection{Code: ErrInvalid, Message: err.Error()}
	}
	ok, err := s.st.RevokePersonGrant(handle, slug)
	if err == nil && ok {
		slog.Info("person grant revoked", "user", handle, "paddler", slug)
	}
	return ok, err
}

// RemovePerson forgets a person and revokes every channel acting for them.
// Their message history stays.
func (s *Service) RemovePerson(handle string) (bool, error) {
	ok, err := s.st.DeletePerson(handle)
	if err == nil && ok {
		slog.Info("person removed with their grants and channels", "user", handle)
	}
	return ok, err
}

// People lists the people on this host.
func (s *Service) People() ([]PersonInfo, error) {
	rows, err := s.st.People()
	if err != nil {
		return nil, err
	}
	out := make([]PersonInfo, len(rows))
	for i, p := range rows {
		out[i] = personInfo(p)
	}
	return out, nil
}

// PeopleAdminRequest is one people action from the browser's Paddler Details.
type PeopleAdminRequest struct {
	Action string // list, add, grant, revoke or remove
	Person string // handle; not for list
	Name   string // add only
	Slug   string // the paddler to grant or revoke; for add, grant and revoke
}

// PeopleAdmin runs one browser people action and returns the people on this
// host afterwards. Unlike AddPerson, add refuses a handle already in use and
// grant one that is not, so a stale view cannot rename or re-create a person.
func (s *Service) PeopleAdmin(req PeopleAdminRequest) ([]PersonInfo, error) {
	if req.Action != "list" && req.Person == "" {
		return nil, errors.New("person is required")
	}
	missing := fmt.Errorf("no person %q on this host", req.Person)
	switch req.Action {
	case "list":
	case "add", "grant":
		if req.Slug == "" {
			return nil, errors.New("paddler is required")
		}
		existing, err := s.st.PersonByHandle(req.Person)
		if err != nil {
			return nil, err
		}
		if req.Action == "add" && existing != nil {
			return nil, fmt.Errorf("a person with the handle %q already exists on this host", req.Person)
		}
		if req.Action == "grant" {
			if existing == nil {
				return nil, missing
			}
			req.Name = ""
		}
		if _, err := s.AddPerson(req.Person, req.Name, []string{req.Slug}); err != nil {
			return nil, err
		}
	case "revoke":
		// A grant already gone is what the caller asked for.
		if _, err := s.RevokePersonPaddler(req.Person, req.Slug); err != nil {
			return nil, err
		}
	case "remove":
		if ok, err := s.RemovePerson(req.Person); err != nil {
			return nil, err
		} else if !ok {
			return nil, missing
		}
	default:
		return nil, fmt.Errorf("unknown people action %q", req.Action)
	}
	return s.People()
}

// localPaddler resolves a reference to a paddler on this host to its slug.
func (s *Service) localPaddler(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	id := PaddlerEndpointID(ref)
	if strings.Contains(ref, ":") || strings.Contains(ref, "~") || strings.HasPrefix(ref, "@") {
		var err error
		if id, err = s.localEndpoint(ref); err != nil {
			return "", err
		}
	}
	slug, ok := paddlerSlug(id)
	if !ok {
		return "", fmt.Errorf("%q is not a paddler: people and channels can only message paddlers", ref)
	}
	if _, ok := s.paddlerEndpoint(slug); !ok {
		return "", fmt.Errorf("no paddler %q on this host", slug)
	}
	return slug, nil
}

// personMayReach reports whether a non-owner person is granted the local
// endpoint agent, a paddler (perhaps by a former slug).
func (s *Service) personMayReach(handle, agent string) (bool, error) {
	slug, ok := paddlerSlug(agent)
	if !ok {
		return false, nil
	}
	if current, err := s.st.CurrentPaddlerSlug(slug); err != nil {
		return false, err
	} else if current != "" {
		slug = current
	}
	return s.st.PersonMayReach(handle, slug)
}

// actingFor is the people tag set a session sending on threadID acts for.
func (s *Service) actingFor(sessionID, threadID string) []string {
	people, err := s.st.ActingFor(sessionID, threadID)
	if err != nil {
		slog.Error("acting-for lookup failed; sending without people tags", "session_id", sessionID, "thread_id", threadID, "error", err)
	}
	return people
}

// noteActingFor records that sess, and env's thread, now act for env's
// people.
func (s *Service) noteActingFor(sessionID string, env Envelope) {
	if len(env.People) == 0 || env.Kind == KindSystem {
		return
	}
	if err := s.st.NoteActingFor(sessionID, env.ThreadID, env.People); err != nil {
		slog.Error("acting-for record failed", "session_id", sessionID, "thread_id", env.ThreadID, "envelope_id", env.ID, "error", err)
		return
	}
	slog.Info("session acts for people", "session_id", sessionID, "thread_id", env.ThreadID, "envelope_id", env.ID, "people", strings.Join(env.People, ","))
}

// unauthorizedPerson returns the first people tag on env this host does not
// accept, or "". People of this host are always accepted. Another host's
// owner is accepted when this host grants that host operate or more, or on
// an invite link with that host; any
// other person only when settings.federation.acceptPeople lists them.
func (s *Service) unauthorizedPerson(env Envelope) string {
	self := s.selfID()
	for _, p := range env.People {
		host, handle, ok := strings.Cut(p, "/")
		if !ok || host == "" || !ValidUserHandle(handle) {
			return p
		}
		if host == self {
			continue
		}
		if handle == OwnerHandle {
			if env.Grant != "" && host == env.From.Host {
				continue // Accepting an invite accepts its host's owner.
			}
			if access, ok := s.opts.Federation.(federationAccess); ok && access.AccessLevelFor(host) >= federation.LevelOperate {
				continue
			}
		}
		if !slices.ContainsFunc(s.opts.AcceptPeople, func(pattern string) bool {
			m, err := path.Match(pattern, p)
			return err == nil && m
		}) {
			return p
		}
	}
	return ""
}
