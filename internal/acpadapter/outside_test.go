package acpadapter

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/workspacefs"
)

type fakePaddlerGrants struct {
	slug string
	dirs []string
}

func (f *fakePaddlerGrants) SessionPaddlerFileGrants(string) (string, []string, error) {
	return f.slug, slices.Clone(f.dirs), nil
}

func (f *fakePaddlerGrants) AddPaddlerFileGrant(slug, dir, actor string) error {
	if slug != f.slug || actor != "user" {
		return errors.New("unexpected grant owner")
	}
	f.dirs = append(f.dirs, dir)
	return nil
}

func newOutsideAdapter(t *testing.T, grants PaddlerFileGrants) *Adapter {
	t.Helper()
	fs, err := workspacefs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := AdapterConfig{SessionID: "s1", WorkspaceFS: fs}
	if grants != nil {
		cfg.PaddlerFileGrants = grants
	}
	return &Adapter{cfg: cfg, ctx: ctx, events: make(chan eventlog.Event, 16), permissions: map[string]pendingPermission{}, outside: &OutsideGrants{}}
}

// outsideCall runs authorizeOutside for path and answers its approval with
// pick (nil expects no approval). pick sees the offered options.
func outsideCall(t *testing.T, a *Adapter, path string, pick func([]ApprovalOption) string) error {
	t.Helper()
	type result struct {
		path string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		got, err := a.authorizeOutside(context.Background(), "acp-1", "write", path)
		done <- result{got, err}
	}()
	if pick != nil {
		var req struct {
			Kind    string           `json:"kind"`
			ReqID   string           `json:"reqId"`
			Options []ApprovalOption `json:"options"`
		}
		// Answering an approval emits a status event; skip those.
		for req.Kind != "permission_request" {
			select {
			case ev := <-a.events:
				if err := json.Unmarshal(ev.Payload, &req); err != nil {
					t.Fatal(err)
				}
			case r := <-done:
				t.Fatalf("authorizeOutside returned %v without asking", r.err)
			case <-time.After(5 * time.Second):
				t.Fatal("no permission request")
			}
		}
		if err := a.RespondPermission(req.ReqID, pick(req.Options)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case r := <-done:
		if r.err == nil && r.path != path {
			t.Fatalf("authorized path = %s, want %s", r.path, path)
		}
		return r.err
	case <-time.After(5 * time.Second):
		t.Fatal("authorizeOutside did not return")
		return nil
	}
}

func TestOutsidePaddlerGrant(t *testing.T) {
	grants := &fakePaddlerGrants{slug: "scribe"}
	a := newOutsideAdapter(t, grants)
	data := filepath.Join(t.TempDir(), "data")
	file := filepath.Join(data, "sub", "notes.md")

	var offered []ApprovalOption
	err := outsideCall(t, a, file, func(options []ApprovalOption) string {
		offered = options
		for _, o := range options {
			if o.Name == data {
				return o.OptionID
			}
		}
		t.Fatalf("no paddler option for %s in %#v", data, options)
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	// Deny precedes the path options; the paths run from the file's directory
	// up to, not including, the filesystem root.
	deny := slices.IndexFunc(offered, func(o ApprovalOption) bool { return o.OptionID == outsideReject })
	var paths []string
	for i, o := range offered {
		if o.Group == "" {
			continue
		}
		if i < deny || !strings.Contains(o.Group, "scribe") {
			t.Fatalf("paddler option %d = %#v (deny at %d)", i, o, deny)
		}
		paths = append(paths, o.Name)
	}
	if want := paddlerGrantDirs(filepath.Dir(file)); !slices.Equal(paths, want) || paths[0] != filepath.Dir(file) || slices.Contains(paths, "/") {
		t.Fatalf("paddler paths = %v, want %v", paths, want)
	}
	if !slices.Equal(grants.dirs, []string{data}) {
		t.Fatalf("saved grants = %v, want [%s]", grants.dirs, data)
	}

	// The saved grant covers another file under it without asking, in any
	// session that reads the same store.
	if err := outsideCall(t, newOutsideAdapter(t, grants), filepath.Join(data, "other.txt"), nil); err != nil {
		t.Fatal(err)
	}
	// Revoking it takes effect at once, even in the session that granted it.
	grants.dirs = nil
	err = outsideCall(t, a, filepath.Join(data, "other.txt"), func([]ApprovalOption) string { return outsideReject })
	if _, ok := err.(*outsideDenied); !ok {
		t.Fatalf("after revoke = %v, want denial", err)
	}
}

func TestOutsideUploadDirNeedsNoApproval(t *testing.T) {
	a := newOutsideAdapter(t, nil)
	uploads := filepath.Join(t.TempDir(), "uploads")
	a.cfg.UploadDir = filepath.Join(uploads, "s1")
	if err := outsideCall(t, a, filepath.Join(a.cfg.UploadDir, "report.pdf"), nil); err != nil {
		t.Fatal(err)
	}
	// Another session's uploads are still outside this one's reach.
	err := outsideCall(t, a, filepath.Join(uploads, "s2", "report.pdf"), func([]ApprovalOption) string { return outsideReject })
	if _, ok := err.(*outsideDenied); !ok {
		t.Fatalf("sibling upload dir = %v, want denial", err)
	}
}

func TestOutsideNoPaddlerOptions(t *testing.T) {
	for name, grants := range map[string]PaddlerFileGrants{"no store": nil, "not a paddler": &fakePaddlerGrants{}} {
		a := newOutsideAdapter(t, grants)
		err := outsideCall(t, a, filepath.Join(t.TempDir(), "x.txt"), func(options []ApprovalOption) string {
			for _, o := range options {
				if o.Group != "" {
					t.Errorf("%s: unexpected paddler option %#v", name, o)
				}
			}
			return outsideAllowOnce
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
