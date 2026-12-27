// Package vault reads and creates Login items in a Bitwarden vault through
// the official `bw` CLI. Its only edit is adding a hidden field to a Login;
// it never changes or deletes existing values. The daemon holds the session key in memory only; agent
// processes never see it, the master password, or any fill-only value.
package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	StatusUnauthenticated = "unauthenticated"
	StatusLocked          = "locked"
	StatusUnlocked        = "unlocked"

	// FieldUsername, FieldPassword and FieldTOTP name a Login's built-in
	// fields; any other field name refers to a custom field.
	FieldUsername = "username"
	FieldPassword = "password"
	FieldTOTP     = "totp"

	DefaultIdleLock = 30 * time.Minute
	commandTimeout  = 90 * time.Second
)

var (
	ErrLocked          = errors.New("bitwarden vault is locked")
	ErrUnauthenticated = errors.New("bitwarden CLI is not logged in")
	ErrNoSuchItem      = errors.New("no such Bitwarden login for this origin")
	ErrNoSuchField     = errors.New("the login has no such field")
	ErrFieldExists     = errors.New("the login already has a field with that name; choose another name")
)

// Runner executes the bw CLI. env holds the full child environment; stdin is
// empty when nil.
type Runner func(ctx context.Context, command string, env []string, stdin []byte, args ...string) ([]byte, error)

type Options struct {
	// Command is the bw executable; empty resolves `bw` on PATH, then
	// ~/.local/bin/bw.
	Command string
	// AppDataDir is the CLI data directory Tandem owns, so locking or
	// unlocking never touches the user's own terminal bw session.
	AppDataDir string
	// IdleLock discards the session key after this long without use; zero
	// disables idle locking.
	IdleLock time.Duration
	// OnLock runs after the vault locks, so dependent grants can be revoked.
	OnLock func()
	Runner Runner
}

// State is what the daemon reports about the vault; it never includes the
// session key.
type State struct {
	Status     string `json:"status"`
	ServerURL  string `json:"serverUrl,omitempty"`
	UserEmail  string `json:"userEmail,omitempty"`
	AppDataDir string `json:"appDataDir"`
}

// Login is the agent-visible metadata of a Login item.
type Login struct {
	ItemID    string   `json:"itemId"`
	Name      string   `json:"name"`
	Username  string   `json:"username,omitempty"`
	Hosts     []string `json:"hosts,omitempty"`
	HasTOTP   bool     `json:"hasTotp"`
	HasHidden bool     `json:"hasHidden,omitempty"`
	// Fields names everything a grant on this login can fill.
	Fields []string `json:"fields"`
}

type Vault struct {
	opts  Options
	mu    sync.Mutex // serializes every bw invocation and guards key/timer
	key   []byte
	timer *time.Timer
}

func New(opts Options) *Vault {
	if opts.Runner == nil {
		opts.Runner = execRunner
	}
	return &Vault{opts: opts}
}

func (v *Vault) command() (string, error) {
	if v.opts.Command != "" {
		return v.opts.Command, nil
	}
	if path, err := exec.LookPath("bw"); err == nil {
		return path, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, ".local", "bin", "bw")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("the Bitwarden CLI (bw) is not installed; install it from https://bitwarden.com/help/cli/")
}

// SetupCommands are the terminal commands a user runs once to log the
// Tandem-owned CLI data directory in.
func (v *Vault) SetupCommands() []string {
	prefix := "BITWARDENCLI_APPDATA_DIR=" + v.opts.AppDataDir + " bw"
	return []string{prefix + " config server <server-url>   # only for a self-hosted or EU server", prefix + " login"}
}

func (v *Vault) env(extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+len(extra)+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "BW_") || strings.HasPrefix(kv, "BITWARDENCLI_APPDATA_DIR=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "BITWARDENCLI_APPDATA_DIR="+v.opts.AppDataDir, "BW_NOINTERACTION=true")
	return append(env, extra...)
}

// run invokes bw; callers hold v.mu.
func (v *Vault) run(ctx context.Context, withKey bool, extraEnv []string, args ...string) ([]byte, error) {
	return v.runInput(ctx, withKey, extraEnv, nil, args...)
}

func (v *Vault) runInput(ctx context.Context, withKey bool, extraEnv []string, stdin []byte, args ...string) ([]byte, error) {
	cmd, err := v.command()
	if err != nil {
		return nil, err
	}
	if withKey {
		if v.key == nil {
			return nil, ErrLocked
		}
		extraEnv = append(extraEnv, "BW_SESSION="+string(v.key))
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	started := time.Now()
	out, err := v.opts.Runner(ctx, cmd, v.env(extraEnv...), stdin, args...)
	elapsed := time.Since(started)
	if err != nil {
		slog.Warn("bitwarden CLI failed", "command", args[0], "elapsed_ms", elapsed.Milliseconds(), "error", err)
		if withKey && isLockedError(err) {
			v.dropKeyLocked("cli_reported_locked")
			return nil, ErrLocked
		}
		return nil, err
	}
	slog.Debug("bitwarden CLI ran", "command", args[0], "elapsed_ms", elapsed.Milliseconds())
	if withKey {
		v.touchLocked()
	}
	return out, nil
}

func isLockedError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "vault is locked") || strings.Contains(msg, "you are not logged in")
}

func (v *Vault) touchLocked() {
	if v.opts.IdleLock <= 0 || v.key == nil {
		return
	}
	if v.timer != nil {
		v.timer.Stop()
	}
	v.timer = time.AfterFunc(v.opts.IdleLock, func() { v.Lock("idle") })
}

func (v *Vault) dropKeyLocked(reason string) {
	if v.key == nil {
		return
	}
	for i := range v.key {
		v.key[i] = 0
	}
	v.key = nil
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
	}
	slog.Info("bitwarden vault locked", "reason", reason)
	if v.opts.OnLock != nil {
		go v.opts.OnLock()
	}
}

func (v *Vault) State(ctx context.Context) (State, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	out, err := v.run(ctx, false, nil, "status")
	if err != nil {
		return State{}, err
	}
	var status struct {
		ServerURL *string `json:"serverUrl"`
		UserEmail string  `json:"userEmail"`
		Status    string  `json:"status"`
	}
	if err := json.Unmarshal(lastJSON(out), &status); err != nil {
		return State{}, fmt.Errorf("parse bw status: %w", err)
	}
	state := State{Status: status.Status, UserEmail: status.UserEmail, AppDataDir: v.opts.AppDataDir}
	if status.ServerURL != nil {
		state.ServerURL = *status.ServerURL
	}
	switch {
	case state.Status == StatusUnauthenticated:
		v.dropKeyLocked("cli_logged_out")
	case v.key != nil:
		state.Status = StatusUnlocked
	default:
		// Without Tandem's in-memory key the vault is locked to Tandem even
		// if the data directory still records an unlocked session.
		state.Status = StatusLocked
	}
	return state, nil
}

// Unlock exchanges the master password for a session key, then syncs.
func (v *Vault) Unlock(ctx context.Context, password []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	out, err := v.run(ctx, false, []string{"TANDEM_BW_PASSWORD=" + string(password)}, "unlock", "--raw", "--passwordenv", "TANDEM_BW_PASSWORD")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not logged in") {
			return ErrUnauthenticated
		}
		if strings.Contains(strings.ToLower(err.Error()), "invalid master password") {
			return errors.New("invalid master password")
		}
		return err
	}
	key := bytes.TrimSpace(out)
	if len(key) == 0 {
		return errors.New("bw unlock returned no session key")
	}
	v.dropKeyLocked("relock_before_unlock")
	v.key = append([]byte(nil), key...)
	for i := range out {
		out[i] = 0
	}
	slog.Info("bitwarden vault unlocked")
	v.touchLocked()
	if _, err := v.run(ctx, true, nil, "sync"); err != nil {
		slog.Warn("bitwarden sync after unlock failed; using the cached vault", "error", err)
	}
	return nil
}

// Lock discards the session key and locks the CLI data directory.
func (v *Vault) Lock(reason string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.key == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := v.run(ctx, false, nil, "lock"); err != nil {
		slog.Warn("bw lock failed; discarding the session key anyway", "error", err)
	}
	v.dropKeyLocked(reason)
}

type item struct {
	ID    string `json:"id"`
	Type  int    `json:"type"`
	Name  string `json:"name"`
	Login *struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TOTP     string `json:"totp"`
		URIs     []struct {
			URI string `json:"uri"`
		} `json:"uris"`
	} `json:"login"`
	Fields []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
		Type  int    `json:"type"`
	} `json:"fields"`
}

const (
	fieldTypeText   = 0
	fieldTypeHidden = 1
)

func (it item) metadata() Login {
	login := Login{ItemID: it.ID, Name: it.Name, Fields: []string{}}
	if it.Login != nil {
		login.Username = it.Login.Username
		seen := map[string]bool{}
		for _, u := range it.Login.URIs {
			host := uriHost(u.URI)
			if host != "" && !seen[host] {
				seen[host] = true
				login.Hosts = append(login.Hosts, host)
			}
		}
		if it.Login.Username != "" {
			login.Fields = append(login.Fields, FieldUsername)
		}
		if it.Login.Password != "" {
			login.Fields = append(login.Fields, FieldPassword)
		}
		if it.Login.TOTP != "" {
			login.HasTOTP = true
			login.Fields = append(login.Fields, FieldTOTP)
		}
	}
	for _, f := range it.Fields {
		if f.Name == "" || f.Value == "" || (f.Type != fieldTypeText && f.Type != fieldTypeHidden) || reservedField(f.Name) {
			continue
		}
		login.HasHidden = login.HasHidden || f.Type == fieldTypeHidden
		login.Fields = append(login.Fields, f.Name)
	}
	return login
}

func reservedField(name string) bool {
	return name == FieldUsername || name == FieldPassword || name == FieldTOTP
}

func uriHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// lastJSON skips any warning lines bw prints before its JSON output.
func lastJSON(out []byte) []byte {
	out = bytes.TrimSpace(out)
	if i := bytes.IndexAny(out, "[{"); i > 0 {
		return out[i:]
	}
	return out
}

func (v *Vault) listLocked(ctx context.Context, origin string) ([]item, error) {
	out, err := v.run(ctx, true, nil, "list", "items", "--url", origin)
	if err != nil {
		return nil, err
	}
	var items []item
	if err := json.Unmarshal(lastJSON(out), &items); err != nil {
		return nil, fmt.Errorf("parse bw list: %w", err)
	}
	logins := items[:0]
	for _, it := range items {
		if it.Type == 1 && it.Login != nil {
			logins = append(logins, it)
		}
	}
	return logins, nil
}

// List returns metadata of the Logins Bitwarden matches to origin under the
// items' own URI match rules. There is deliberately no unscoped listing.
func (v *Vault) List(ctx context.Context, origin string) ([]Login, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	items, err := v.listLocked(ctx, origin)
	if err != nil {
		return nil, err
	}
	logins := make([]Login, 0, len(items))
	for _, it := range items {
		logins = append(logins, it.metadata())
	}
	return logins, nil
}

func (v *Vault) findLocked(ctx context.Context, origin, itemID string) (item, error) {
	items, err := v.listLocked(ctx, origin)
	if err != nil {
		return item{}, err
	}
	for _, it := range items {
		if it.ID == itemID {
			return it, nil
		}
	}
	return item{}, ErrNoSuchItem
}

// Lookup returns a Login's metadata only if Bitwarden matches it to origin.
func (v *Vault) Lookup(ctx context.Context, origin, itemID string) (Login, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	it, err := v.findLocked(ctx, origin, itemID)
	if err != nil {
		return Login{}, err
	}
	return it.metadata(), nil
}

// Value returns one fillable value of a Login that still matches origin.
func (v *Vault) Value(ctx context.Context, origin, itemID, field string) ([]byte, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	it, err := v.findLocked(ctx, origin, itemID)
	if err != nil {
		return nil, false, err
	}
	switch field {
	case FieldUsername:
		if it.Login.Username != "" {
			return []byte(it.Login.Username), false, nil
		}
	case FieldPassword:
		if it.Login.Password != "" {
			return []byte(it.Login.Password), true, nil
		}
	case FieldTOTP:
		if it.Login.TOTP != "" {
			out, err := v.run(ctx, true, nil, "get", "totp", itemID)
			if err != nil {
				return nil, false, err
			}
			code := bytes.TrimSpace(out)
			if len(code) == 0 {
				return nil, false, errors.New("bw returned no TOTP code")
			}
			return append([]byte(nil), code...), true, nil
		}
	default:
		for _, f := range it.Fields {
			if f.Name == field && f.Value != "" && (f.Type == fieldTypeText || f.Type == fieldTypeHidden) {
				return []byte(f.Value), f.Type == fieldTypeHidden, nil
			}
		}
	}
	return nil, false, ErrNoSuchField
}

func execRunner(ctx context.Context, command string, env []string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		// Input is secret, and stdout could echo it into errors and logs.
		if msg == "" && stdin == nil {
			msg = strings.TrimSpace(stdout.String())
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("%s: %s", err, msg)
	}
	return stdout.Bytes(), nil
}
