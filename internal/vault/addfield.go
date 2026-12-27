package vault

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
)

// MaxFieldBytes keeps a value under Bitwarden's 5000-character limit on an
// encrypted custom field.
const MaxFieldBytes = 3000

// AddField adds a hidden custom field to a Login that matches origin. It
// refuses to touch an existing field. bw replaces the whole item, so the item
// is synced and re-read first and everything else in it is sent back as read.
func (v *Vault) AddField(ctx context.Context, origin, itemID, name string, value []byte) error {
	if name == "" || reservedField(name) {
		return errors.New("choose a custom field name other than username, password, or totp")
	}
	if len(value) == 0 || len(value) > MaxFieldBytes {
		return fmt.Errorf("a field value must be between 1 and %d bytes", MaxFieldBytes)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := v.run(ctx, true, nil, "sync"); err != nil {
		return fmt.Errorf("could not sync Bitwarden before editing the login, so nothing was changed: %w", err)
	}
	if _, err := v.findLocked(ctx, origin, itemID); err != nil {
		return err
	}
	out, err := v.run(ctx, true, nil, "get", "item", itemID)
	if err != nil {
		return err
	}
	defer clear(out)
	// Raw values keep every property Tandem does not know about.
	var full map[string]json.RawMessage
	if err := json.Unmarshal(lastJSON(out), &full); err != nil {
		return errors.New("bw returned an unreadable login")
	}
	var fields []json.RawMessage
	if raw := full["fields"]; raw != nil {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return errors.New("bw returned unreadable custom fields")
		}
	}
	for _, raw := range fields {
		var field struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &field); err != nil {
			return errors.New("bw returned an unreadable custom field")
		}
		if field.Name == name {
			return ErrFieldExists
		}
	}
	added, err := json.Marshal(map[string]any{"name": name, "value": string(value), "type": fieldTypeHidden, "linkedId": nil})
	if err != nil {
		return err
	}
	if full["fields"], err = json.Marshal(append(fields, added)); err != nil {
		return err
	}
	encoded, err := json.Marshal(full)
	if err != nil {
		return err
	}
	defer clear(encoded)
	stdin := make([]byte, base64.StdEncoding.EncodedLen(len(encoded)))
	base64.StdEncoding.Encode(stdin, encoded)
	defer clear(stdin)
	saved, err := v.runInput(ctx, true, nil, stdin, "edit", "item", itemID)
	if errors.Is(err, ErrLocked) {
		return err
	}
	if err != nil {
		return fmt.Errorf("saving the field failed; check the login in Bitwarden: %w", err)
	}
	defer clear(saved)
	var after item
	if json.Unmarshal(lastJSON(saved), &after) == nil && after.ID == itemID && len(after.Fields) == len(fields)+1 {
		for _, f := range after.Fields {
			if f.Name == name && f.Value == string(value) && f.Type == fieldTypeHidden {
				slog.Info("bitwarden field added", "item_id", itemID, "origin", origin, "bytes", len(value))
				return nil
			}
		}
	}
	return errors.New("Bitwarden did not confirm the new field; check the login in Bitwarden")
}
