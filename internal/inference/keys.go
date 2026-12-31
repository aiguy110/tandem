package inference

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/store"
)

// Key prefixes. A scoped key names what it acts for and carries an HMAC of
// that name, so it needs no storage and survives agent relaunches; it stops
// working once its session closes or its script run ends.
const (
	sessionKeyPrefix = "tdi_s."
	runKeyPrefix     = "tdi_r."
	namedKeyPrefix   = "tdi_k_"
)

// Caller is who sent a /v1 request, for logs.
type Caller struct {
	// Kind is "daemon" (the daemon token), "session", "run" or "key".
	Kind string
	// ID is the session ID, script run ID, or key name.
	ID string
}

// Keys authenticates /v1 requests and issues the credentials they carry.
type Keys struct {
	token  string
	secret []byte
	store  *store.Store
	// SessionOpen and RunActive report whether a scoped key's session or
	// script run may still use it. Nil refuses every such key.
	SessionOpen func(sessionID string) bool
	RunActive   func(runID string) bool
}

// NewKeys derives scoped keys from the daemon token: rotating the token
// revokes them all. Named keys live in st.
func NewKeys(token string, st *store.Store) *Keys {
	sum := sha256.Sum256([]byte("tandem inference scoped keys\x00" + token))
	return &Keys{token: token, secret: sum[:], store: st}
}

// SessionKey is the /v1 credential for one agent session on this host.
func (k *Keys) SessionKey(sessionID string) string {
	return k.scoped(sessionKeyPrefix, sessionID)
}

// RunKey is the /v1 credential for one automation script run.
func (k *Keys) RunKey(runID string) string {
	return k.scoped(runKeyPrefix, runID)
}

func (k *Keys) scoped(prefix, id string) string {
	return prefix + base64.RawURLEncoding.EncodeToString([]byte(id)) + "." + base64.RawURLEncoding.EncodeToString(k.mac(prefix, id))
}

func (k *Keys) mac(prefix, id string) []byte {
	m := hmac.New(sha256.New, k.secret)
	m.Write([]byte(prefix))
	m.Write([]byte(id))
	return m.Sum(nil)
}

// Authenticate resolves a bearer credential to its caller.
func (k *Keys) Authenticate(credential string) (Caller, bool) {
	switch {
	case credential == "":
		return Caller{}, false
	case strings.HasPrefix(credential, sessionKeyPrefix):
		id, ok := k.verifyScoped(sessionKeyPrefix, credential)
		if !ok || k.SessionOpen == nil || !k.SessionOpen(id) {
			return Caller{}, false
		}
		return Caller{Kind: modelcall.CallerSession, ID: id}, true
	case strings.HasPrefix(credential, runKeyPrefix):
		id, ok := k.verifyScoped(runKeyPrefix, credential)
		if !ok || k.RunActive == nil || !k.RunActive(id) {
			return Caller{}, false
		}
		return Caller{Kind: "run", ID: id}, true
	case strings.HasPrefix(credential, namedKeyPrefix):
		if k.store == nil {
			return Caller{}, false
		}
		key, err := k.store.InferenceKeyByTokenHash(hashKey(credential))
		if err != nil {
			slog.Error("inference key lookup failed", "error", err)
			return Caller{}, false
		}
		if key == nil {
			return Caller{}, false
		}
		if err := k.store.TouchInferenceKey(key.Name); err != nil {
			slog.Warn("inference key use not recorded", "key", key.Name, "error", err)
		}
		return Caller{Kind: "key", ID: key.Name}, true
	case k.token != "" && len(credential) == len(k.token) && subtle.ConstantTimeCompare([]byte(credential), []byte(k.token)) == 1:
		return Caller{Kind: "daemon"}, true
	}
	return Caller{}, false
}

func (k *Keys) verifyScoped(prefix, credential string) (string, bool) {
	encodedID, encodedMAC, ok := strings.Cut(strings.TrimPrefix(credential, prefix), ".")
	if !ok {
		return "", false
	}
	id, err := base64.RawURLEncoding.DecodeString(encodedID)
	if err != nil || len(id) == 0 {
		return "", false
	}
	got, err := base64.RawURLEncoding.DecodeString(encodedMAC)
	if err != nil || !hmac.Equal(got, k.mac(prefix, string(id))) {
		return "", false
	}
	return string(id), true
}

// KeyInfo describes a named key without its secret.
type KeyInfo struct {
	Name       string `json:"name"`
	CreatedAt  string `json:"createdAt"`
	LastUsedAt string `json:"lastUsedAt,omitempty"`
}

var keyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ErrKeyExists is returned by Create for a name already in use.
var ErrKeyExists = errors.New("an inference key with that name already exists")

// Create issues a named key for a tool outside Tandem. The key is returned
// once; only its hash is stored.
func (k *Keys) Create(name string) (KeyInfo, string, error) {
	if !keyName.MatchString(name) {
		return KeyInfo{}, "", errors.New("key name must match " + keyName.String())
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return KeyInfo{}, "", err
	}
	secret := namedKeyPrefix + base64.RawURLEncoding.EncodeToString(raw)
	row := store.InferenceKey{Name: name, TokenHash: hashKey(secret), CreatedAt: time.Now().UnixMilli()}
	if err := k.store.AddInferenceKey(row); err != nil {
		if errors.Is(err, store.ErrInferenceKeyExists) {
			return KeyInfo{}, "", ErrKeyExists
		}
		return KeyInfo{}, "", err
	}
	slog.Info("inference key created", "key", name)
	return keyInfo(row), secret, nil
}

// List returns the named keys.
func (k *Keys) List() ([]KeyInfo, error) {
	rows, err := k.store.InferenceKeys()
	if err != nil {
		return nil, err
	}
	out := make([]KeyInfo, len(rows))
	for i, row := range rows {
		out[i] = keyInfo(row)
	}
	return out, nil
}

// Revoke deletes a named key, reporting whether it existed.
func (k *Keys) Revoke(name string) (bool, error) {
	ok, err := k.store.DeleteInferenceKey(name)
	if err == nil && ok {
		slog.Info("inference key revoked", "key", name)
	}
	return ok, err
}

func keyInfo(row store.InferenceKey) KeyInfo {
	out := KeyInfo{Name: row.Name, CreatedAt: time.UnixMilli(row.CreatedAt).UTC().Format(time.RFC3339)}
	if row.LastUsedAt > 0 {
		out.LastUsedAt = time.UnixMilli(row.LastUsedAt).UTC().Format(time.RFC3339)
	}
	return out
}

func hashKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
