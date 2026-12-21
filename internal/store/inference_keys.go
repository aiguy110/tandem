package store

import (
	"database/sql"
	"errors"
	"strings"
)

// Inference keys let tools outside Tandem call the daemon's OpenAI-compatible
// /v1 routes (docs/inference.md). Only a hash of each key is kept.
const inferenceKeySchema = `
CREATE TABLE IF NOT EXISTS inference_keys (
        name       TEXT PRIMARY KEY,
        tokenHash  TEXT NOT NULL UNIQUE,
        createdAt  INTEGER NOT NULL,
        lastUsedAt INTEGER NOT NULL DEFAULT 0
      );`

// InferenceKey is one named /v1 credential.
type InferenceKey struct {
	Name       string
	TokenHash  string
	CreatedAt  int64
	LastUsedAt int64
}

// ErrInferenceKeyExists is returned when an inference key name is taken.
var ErrInferenceKeyExists = errors.New("an inference key with that name already exists")

const inferenceKeyColumns = `name, tokenHash, createdAt, lastUsedAt`

func scanInferenceKey(row interface{ Scan(...any) error }) (InferenceKey, error) {
	var k InferenceKey
	err := row.Scan(&k.Name, &k.TokenHash, &k.CreatedAt, &k.LastUsedAt)
	return k, err
}

// AddInferenceKey stores a new inference key.
func (s *Store) AddInferenceKey(k InferenceKey) error {
	if k.Name == "" || k.TokenHash == "" {
		return errors.New("invalid inference key")
	}
	if k.CreatedAt == 0 {
		k.CreatedAt = s.now().UnixMilli()
	}
	_, err := s.db.Exec(`INSERT INTO inference_keys (`+inferenceKeyColumns+`) VALUES (?, ?, ?, 0)`, k.Name, k.TokenHash, k.CreatedAt)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: inference_keys.name") {
		return ErrInferenceKeyExists
	}
	return err
}

// InferenceKeyByTokenHash finds the key with this hash, or nil.
func (s *Store) InferenceKeyByTokenHash(hash string) (*InferenceKey, error) {
	k, err := scanInferenceKey(s.db.QueryRow(`SELECT `+inferenceKeyColumns+` FROM inference_keys WHERE tokenHash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// InferenceKeys lists every inference key, by name.
func (s *Store) InferenceKeys() ([]InferenceKey, error) {
	rows, err := s.db.Query(`SELECT ` + inferenceKeyColumns + ` FROM inference_keys ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InferenceKey
	for rows.Next() {
		k, err := scanInferenceKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteInferenceKey revokes a key. It reports whether the key existed.
func (s *Store) DeleteInferenceKey(name string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM inference_keys WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// TouchInferenceKey records that a key was used.
func (s *Store) TouchInferenceKey(name string) error {
	_, err := s.db.Exec(`UPDATE inference_keys SET lastUsedAt = ? WHERE name = ?`, s.now().UnixMilli(), name)
	return err
}
