package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// federatedAssetStore serves local assets directly and routes assets for a
// namespaced session to the daemon that owns it.
type federatedAssetStore struct {
	local      *assets.Store
	federation *federation.Service
}

type federatedUploadStore struct {
	local      *registry.Registry
	federation *federation.Service
}

func (s federatedUploadStore) Save(sessionID, name string, data []byte) (string, error) {
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if !ok {
		return s.local.Save(sessionID, name, data)
	}
	var envelope struct {
		Error string `json:"error"`
		Path  string `json:"path"`
	}
	err := remoteUploadCall(s.federation, hostID, map[string]any{
		"t": "save_upload", "sessionId": localID, "name": name,
		"bytesB64": base64.StdEncoding.EncodeToString(data),
	}, &envelope)
	if err != nil {
		slog.Warn("remote workspace upload failed", "host_id", hostID, "session_id", localID, "name", name, "bytes", len(data), "error", err)
		return "", err
	}
	return envelope.Path, nil
}

func (s federatedUploadStore) HasConfiguredDirectory(sessionID string) (bool, error) {
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if !ok {
		return s.local.HasConfiguredDirectory(sessionID)
	}
	var envelope struct {
		Error      string `json:"error"`
		Configured bool   `json:"configured"`
	}
	err := remoteUploadCall(s.federation, hostID, map[string]any{
		"t": "has_upload_directory", "sessionId": localID,
	}, &envelope)
	if err != nil {
		slog.Warn("remote upload settings lookup failed", "host_id", hostID, "session_id", localID, "error", err)
		return false, err
	}
	return envelope.Configured, nil
}

// quickSendUploadChunk keeps each relayed quick_send_upload, base64 in JSON,
// well under a host's WebSocket read limit.
const quickSendUploadChunk = 8 << 20

// remoteQuickSendUpload relays a quick-send attachment to the paddler's host
// in chunks, so its size is not bounded by one federation message.
func remoteQuickSendUpload(ctx context.Context, svc *federation.Service, hostID string, body io.Reader) (string, int64, error) {
	id := orchestration.NewQuickSendUploadID()
	buf := make([]byte, quickSendUploadChunk)
	var offset int64
	for {
		n, readErr := io.ReadFull(body, buf)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return "", 0, fmt.Errorf("read quick-send upload: %w", readErr)
		}
		if n > 0 || offset == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
			var envelope struct {
				Size int64 `json:"size"`
			}
			err := remoteUploadCall(svc, hostID, map[string]any{
				"t": "quick_send_upload", "uploadId": id, "offset": offset,
				"bytesB64": base64.StdEncoding.EncodeToString(buf[:n]),
			}, &envelope)
			if err != nil {
				slog.Warn("remote quick-send upload failed", "host_id", hostID, "upload_id", id, "offset", offset, "error", err)
				return "", 0, err
			}
			offset = envelope.Size
		}
		if readErr != nil {
			return id, offset, nil
		}
	}
}

func remoteUploadCall(svc *federation.Service, hostID string, payload any, envelope any) error {
	if svc == nil {
		return errors.New("remote hosts are unavailable")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	response, err := svc.Call(ctx, hostID, raw)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(response, envelope); err != nil {
		return fmt.Errorf("remote host returned an invalid upload response: %w", err)
	}
	var status struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(response, &status); err != nil {
		return err
	}
	if status.Error != "" {
		return errors.New(status.Error)
	}
	return nil
}

func remotePutAsset(_ context.Context, svc *federation.Service, hostID, sessionID string, data []byte, declaredMIME string) (assets.Stored, error) {
	var envelope struct {
		Error    string `json:"error"`
		AssetID  string `json:"assetId"`
		MIMEType string `json:"mimeType"`
		Size     int64  `json:"size"`
	}
	err := remoteUploadCall(svc, hostID, map[string]any{
		"t": "put_asset", "sessionId": sessionID, "mimeType": declaredMIME,
		"bytesB64": base64.StdEncoding.EncodeToString(data),
	}, &envelope)
	if err != nil {
		slog.Warn("remote asset upload failed", "host_id", hostID, "session_id", sessionID, "mime_type", declaredMIME, "bytes", len(data), "error", err)
		return assets.Stored{}, err
	}
	return assets.Stored{AssetID: envelope.AssetID, MIMEType: envelope.MIMEType, Size: envelope.Size}, nil
}

func (s federatedAssetStore) Put(sessionID string, data []byte, declaredMIME string) (assets.Stored, error) {
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if ok {
		return remotePutAsset(context.Background(), s.federation, hostID, localID, data, declaredMIME)
	}
	return s.local.Put(sessionID, data, declaredMIME)
}

func (s federatedAssetStore) Get(sessionID, assetID string) (assets.Stored, error) {
	stored, err := s.local.Get(sessionID, assetID)
	if err == nil {
		return stored, nil
	}
	hostID, localID, ok := wsserver.SplitRemoteSessionID(sessionID)
	if !ok {
		return assets.Stored{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stored, err = remoteAsset(ctx, s.federation, hostID, localID, assetID)
	if err != nil {
		slog.Warn("remote asset fetch failed", "host_id", hostID, "session_id", localID, "asset_id", assetID, "error", err)
		return assets.Stored{}, err
	}
	slog.Debug("remote asset fetched", "host_id", hostID, "session_id", localID, "asset_id", assetID, "bytes", stored.Size)
	return stored, nil
}

// remoteAsset fetches one stored image from the host that owns a federated
// session. The tunnel carries browser-protocol JSON only, so the bytes come
// back base64-encoded, as with remoteMessageAudio.
func remoteAsset(ctx context.Context, svc *federation.Service, hostID, sessionID, assetID string) (assets.Stored, error) {
	if svc == nil {
		return assets.Stored{}, errors.New("remote hosts are unavailable")
	}
	payload, err := json.Marshal(map[string]any{"t": "get_asset", "sessionId": sessionID, "assetId": assetID})
	if err != nil {
		return assets.Stored{}, err
	}
	response, err := svc.Call(ctx, hostID, payload)
	if err != nil {
		return assets.Stored{}, err
	}
	var envelope struct {
		Error    string `json:"error"`
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return assets.Stored{}, fmt.Errorf("remote host returned invalid asset response: %w", err)
	}
	if envelope.Error != "" {
		return assets.Stored{}, errors.New(envelope.Error)
	}
	data, err := base64.StdEncoding.DecodeString(envelope.Data)
	if err != nil {
		return assets.Stored{}, fmt.Errorf("remote host returned undecodable asset: %w", err)
	}
	if len(data) == 0 || envelope.MIMEType == "" {
		return assets.Stored{}, errors.New("remote host returned an empty asset")
	}
	return assets.Stored{AssetID: assetID, MIMEType: envelope.MIMEType, Size: int64(len(data)), Data: data}, nil
}
