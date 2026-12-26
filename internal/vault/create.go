package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
)

const (
	DefaultPasswordLength  = 24
	MinPasswordLength      = 8
	MaxPasswordLength      = 128
	DefaultPasswordSymbols = "!@#$%^&*-_"

	lowercase = "abcdefghijklmnopqrstuvwxyz"
	uppercase = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	digits    = "0123456789"
)

// PasswordPolicy describes a generated password. It always has lowercase and
// uppercase letters and digits; Symbols lists the allowed symbols, one of
// which is always used unless the list is empty.
type PasswordPolicy struct {
	Length  int    `json:"length"`
	Symbols string `json:"symbols"`
}

func (p PasswordPolicy) Validate() error {
	if p.Length < MinPasswordLength || p.Length > MaxPasswordLength {
		return fmt.Errorf("password length must be between %d and %d", MinPasswordLength, MaxPasswordLength)
	}
	for i := 0; i < len(p.Symbols); i++ {
		c := p.Symbols[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte(lowercase+uppercase+digits, c) >= 0 {
			return errors.New("password symbols must be ASCII punctuation, without spaces, letters, or digits")
		}
		if strings.IndexByte(p.Symbols[:i], c) >= 0 {
			return errors.New("password symbols must not repeat")
		}
	}
	return nil
}

func (p PasswordPolicy) generate() ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	alphabet := lowercase + uppercase + digits + p.Symbols
	size := big.NewInt(int64(len(alphabet)))
	password := make([]byte, p.Length)
	// Redrawing the whole password keeps every acceptable one equally likely.
	for {
		for i := range password {
			n, err := rand.Int(rand.Reader, size)
			if err != nil {
				return nil, err
			}
			password[i] = alphabet[n.Int64()]
		}
		if bytes.ContainsAny(password, lowercase) && bytes.ContainsAny(password, uppercase) && bytes.ContainsAny(password, digits) &&
			(p.Symbols == "" || bytes.ContainsAny(password, p.Symbols)) {
			return password, nil
		}
	}
}

// NewLogin is a Login item to create for one origin.
type NewLogin struct {
	Origin   string
	Name     string
	Username string
	Password PasswordPolicy
}

// Create generates a password, saves a new Login, and returns its item ID.
// The password goes to bw over stdin and is never returned.
func (v *Vault) Create(ctx context.Context, in NewLogin) (string, error) {
	password, err := in.Password.generate()
	if err != nil {
		return "", err
	}
	defer clear(password)
	encoded, err := json.Marshal(map[string]any{
		"type": 1, "name": in.Name, "notes": nil, "favorite": false, "fields": []any{}, "reprompt": 0,
		"organizationId": nil, "collectionIds": nil, "folderId": nil,
		"login": map[string]any{
			"username": in.Username, "password": string(password), "totp": nil,
			"uris": []any{map[string]any{"match": nil, "uri": in.Origin}},
		},
	})
	if err != nil {
		return "", err
	}
	defer clear(encoded)
	stdin := make([]byte, base64.StdEncoding.EncodedLen(len(encoded)))
	base64.StdEncoding.Encode(stdin, encoded)
	defer clear(stdin)

	v.mu.Lock()
	defer v.mu.Unlock()
	out, err := v.runInput(ctx, true, nil, stdin, "create", "item")
	if errors.Is(err, ErrLocked) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("saving the login failed; check Bitwarden for a new item before trying again: %w", err)
	}
	defer clear(out)
	var created item
	if json.Unmarshal(lastJSON(out), &created) != nil || created.ID == "" || created.Login == nil || created.Login.Password != string(password) {
		return "", errors.New("Bitwarden did not confirm the new login; check it for a new item before trying again")
	}
	slog.Info("bitwarden login created", "item_id", created.ID, "origin", in.Origin)
	return created.ID, nil
}
