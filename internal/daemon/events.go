package daemon

import (
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/secretbroker"
	"github.com/aiguy110/tandem/internal/vault"
)

// takeoverRequestEvent asks the user to take control of a browser.
type takeoverRequestEvent struct {
	ReqID     string `json:"reqId"`
	Reason    string `json:"reason"`
	BrowserID string `json:"browserId" ts:"optional"`
}

func (takeoverRequestEvent) EventKind() string { return "takeover_request" }

type takeoverResolvedEvent struct {
	ReqID string `json:"reqId"`
}

func (takeoverResolvedEvent) EventKind() string { return "takeover_resolved" }

// secretRequestEvent asks the user for a secret, or for the use of a login in
// the vault. Its usage decides which of the optional fields it has.
type secretRequestEvent struct {
	RequestID string `json:"requestId"`
	Service   string `json:"service"`
	Reason    string `json:"reason"`
	Usage     string `json:"usage" ts:"optional,'http' | 'file' | 'vault' | 'vault_create' | 'vault_capture' | 'vault_file' | 'vault_unlock'"`
	Origin    string `json:"origin"`
	// The file to write, for the usages file and vault_file.
	Path       string `json:"path" ts:"optional"`
	HeaderName string `json:"headerName"`
	*secretLogin
	*secretVaultItem
	*secretFill
	*secretCreate
	*secretCapture
}

func (secretRequestEvent) EventKind() string { return "secret_request" }

// secretLogin is on vault, vault_create, vault_capture and vault_file.
type secretLogin struct {
	ItemName string `json:"itemName"`
	Username string `json:"username"`
}

// secretVaultItem is on vault, vault_capture and vault_file.
type secretVaultItem struct {
	ItemID string   `json:"itemId"`
	Hosts  []string `json:"hosts"`
}

// secretFill is on vault.
type secretFill struct {
	Fields    []string `json:"fields"`
	HasTOTP   bool     `json:"hasTotp"`
	HasHidden bool     `json:"hasHidden"`
}

// secretCreate is on vault_create.
type secretCreate struct {
	PasswordPolicy *vault.PasswordPolicy `json:"passwordPolicy" ts:"nonnull"`
	// The logins the vault already has for the origin.
	Existing []secretbroker.ExistingLogin `json:"existing" ts:"nonnull"`
}

// secretCapture is on vault_capture and vault_file.
type secretCapture struct {
	Field    string `json:"field"`
	Selector string `json:"selector"`
	Copy     bool   `json:"copy"`
}

func newSecretRequestEvent(req secretbroker.Request) secretRequestEvent {
	event := secretRequestEvent{
		RequestID: req.RequestID, Service: req.Service, Reason: req.Reason, Usage: req.Usage,
		Origin: req.Origin, Path: req.Path, HeaderName: req.HeaderName,
	}
	login := &secretLogin{ItemName: req.ItemName, Username: req.Username}
	item := &secretVaultItem{ItemID: req.ItemID, Hosts: req.Hosts}
	switch req.Usage {
	case "vault":
		event.secretLogin, event.secretVaultItem = login, item
		event.secretFill = &secretFill{Fields: req.Fields, HasTOTP: req.HasTOTP, HasHidden: req.HasHidden}
	case "vault_create":
		event.secretLogin = login
		event.secretCreate = &secretCreate{PasswordPolicy: req.PasswordPolicy, Existing: req.Existing}
	case "vault_capture", "vault_file":
		event.secretLogin, event.secretVaultItem = login, item
		event.secretCapture = &secretCapture{Field: req.Field, Selector: req.Selector, Copy: req.Copy}
	}
	return event
}

type secretResolvedEvent struct {
	RequestID string `json:"requestId"`
	Granted   bool   `json:"granted"`
}

func (secretResolvedEvent) EventKind() string { return "secret_resolved" }

// browserInstanceRequestEvent asks the user for an additional browser.
type browserInstanceRequestEvent struct {
	RequestID string                 `json:"requestId"`
	Source    browser.InstanceSource `json:"source"`
	Reason    string                 `json:"reason"`
	Name      string                 `json:"name" ts:"optional"`
	// Empty means mirrored.
	Window string `json:"window" ts:"optional,'native' | ''"`
}

func (browserInstanceRequestEvent) EventKind() string { return "browser_instance_request" }

// browserInstanceResolvedEvent ends a browser_instance_request. One that the
// daemon gave up on after a restart has no browserId or autoApproved.
type browserInstanceResolvedEvent struct {
	RequestID    string  `json:"requestId"`
	Granted      bool    `json:"granted"`
	BrowserID    *string `json:"browserId,omitempty"`
	AutoApproved *bool   `json:"autoApproved,omitempty"`
}

func (browserInstanceResolvedEvent) EventKind() string { return "browser_instance_resolved" }

// audioStateEvent follows the spoken clip of a message.
type audioStateEvent struct {
	State string `json:"state" ts:"'rendering' | 'ready' | 'error'"`
	// The message's first row.
	Seq int64 `json:"seq"`
	// Why rendering failed.
	Message    string `json:"message" ts:"optional"`
	DurationMs int64  `json:"durationMs,omitempty"`
}

func (audioStateEvent) EventKind() string { return "audio_state" }
