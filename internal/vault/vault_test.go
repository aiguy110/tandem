package vault

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeItems = `[
 {"id":"i1","type":1,"name":"GitHub","login":{"username":"me","password":"hunter2pw","totp":"otpauth://x","uris":[{"uri":"https://github.com/login"},{"uri":"github.com"}]},
  "fields":[{"name":"pin","value":"9876","type":1},{"name":"note","value":"plain","type":0},{"name":"flag","value":"true","type":2}],"notes":"secret notes"},
 {"id":"n1","type":2,"name":"A secure note"}
]`

// createReply stands in for bw create: it decodes the piped item and returns
// it with an ID, like the CLI does.
var createReply = func(stdin []byte) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(string(stdin))
	if err != nil {
		return nil, err
	}
	var it map[string]any
	if err := json.Unmarshal(raw, &it); err != nil {
		return nil, err
	}
	it["id"] = "new1"
	return json.Marshal(it)
}

func fakeVault(t *testing.T, onLock func()) (*Vault, *[]string) {
	t.Helper()
	var calls []string
	runner := func(_ context.Context, command string, env []string, stdin []byte, args ...string) ([]byte, error) {
		if command != "/fake/bw" || !slices.Contains(env, "BITWARDENCLI_APPDATA_DIR=/data/bw") {
			t.Fatalf("unexpected command %q or env", command)
		}
		session := ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "BW_SESSION="); ok {
				session = v
			}
		}
		calls = append(calls, args[0])
		switch args[0] {
		case "status":
			return []byte(`{"serverUrl":null,"userEmail":"me@example.com","status":"locked"}`), nil
		case "unlock":
			if !slices.Contains(env, "TANDEM_BW_PASSWORD=correct") {
				return nil, errors.New("exit status 1: Invalid master password.")
			}
			return []byte("SESSIONKEY\n"), nil
		case "sync", "lock":
			return nil, nil
		}
		if session != "SESSIONKEY" {
			return nil, errors.New("exit status 1: Vault is locked.")
		}
		switch {
		case slices.Equal(args, []string{"create", "item"}):
			return createReply(stdin)
		case slices.Equal(args, []string{"get", "item", "i1"}):
			return []byte(fakeFullItem), nil
		case slices.Equal(args, []string{"edit", "item", "i1"}):
			return editReply(stdin)
		case args[0] == "list" && slices.Equal(args, []string{"list", "items", "--url", "https://github.com"}):
			return []byte(fakeItems), nil
		case args[0] == "list":
			return []byte(`[]`), nil
		case args[0] == "get" && args[1] == "totp":
			return []byte("123456\n"), nil
		}
		return nil, errors.New("unexpected args")
	}
	return New(Options{Command: "/fake/bw", AppDataDir: "/data/bw", OnLock: onLock, Runner: runner}), &calls
}

func TestVaultUnlockListValueLock(t *testing.T) {
	var locked atomic.Bool
	v, _ := fakeVault(t, func() { locked.Store(true) })
	ctx := context.Background()
	if _, err := v.List(ctx, "https://github.com"); !errors.Is(err, ErrLocked) {
		t.Fatalf("list while locked: %v", err)
	}
	if err := v.Unlock(ctx, []byte("wrong")); err == nil || err.Error() != "invalid master password" {
		t.Fatalf("wrong password: %v", err)
	}
	if err := v.Unlock(ctx, []byte("correct")); err != nil {
		t.Fatal(err)
	}
	state, err := v.State(ctx)
	if err != nil || state.Status != StatusUnlocked || state.UserEmail != "me@example.com" {
		t.Fatalf("state = %+v, %v", state, err)
	}
	logins, err := v.List(ctx, "https://github.com")
	if err != nil || len(logins) != 1 {
		t.Fatalf("logins = %+v, %v", logins, err)
	}
	got := logins[0]
	if got.ItemID != "i1" || got.Username != "me" || !got.HasTOTP || !got.HasHidden || !slices.Equal(got.Hosts, []string{"github.com"}) ||
		!slices.Equal(got.Fields, []string{"username", "password", "totp", "pin", "note"}) {
		t.Fatalf("metadata = %+v", got)
	}
	if _, err := v.Lookup(ctx, "https://evil.example", "i1"); !errors.Is(err, ErrNoSuchItem) {
		t.Fatalf("lookup on another origin: %v", err)
	}
	for field, want := range map[string]struct {
		value    string
		fillOnly bool
	}{"username": {"me", false}, "password": {"hunter2pw", true}, "totp": {"123456", true}, "pin": {"9876", true}, "note": {"plain", false}} {
		value, fillOnly, err := v.Value(ctx, "https://github.com", "i1", field)
		if err != nil || string(value) != want.value || fillOnly != want.fillOnly {
			t.Fatalf("Value(%s) = %q %v %v", field, value, fillOnly, err)
		}
	}
	for _, field := range []string{"flag", "notes"} {
		if _, _, err := v.Value(ctx, "https://github.com", "i1", field); !errors.Is(err, ErrNoSuchField) {
			t.Fatalf("Value(%s): %v", field, err)
		}
	}
	v.Lock("test")
	if state, _ := v.State(ctx); state.Status != StatusLocked {
		t.Fatalf("after lock: %+v", state)
	}
	deadline := time.Now().Add(time.Second)
	for !locked.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !locked.Load() {
		t.Fatal("OnLock not called")
	}
}

func TestVaultIdleLock(t *testing.T) {
	v, _ := fakeVault(t, nil)
	v.opts.IdleLock = 20 * time.Millisecond
	if err := v.Unlock(context.Background(), []byte("correct")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := v.List(context.Background(), "https://github.com"); !errors.Is(err, ErrLocked) {
		t.Fatalf("list after idle: %v", err)
	}
}
