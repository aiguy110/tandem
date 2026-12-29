package daemon

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiguy110/tandem/internal/config"
)

// Every operation the automation MCP server posts must reach the automation
// service, which answers an unknown agent with a JSON 400.
func TestServeRoutesAutomationOperations(t *testing.T) {
	home := t.TempDir()
	port := availablePort(t)
	cfg := config.Config{
		Home: home, DBPath: filepath.Join(home, "tandem.db"), TokenPath: filepath.Join(home, "token"),
		AssetsDir: filepath.Join(home, "assets"), Host: "127.0.0.1", Port: port,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, cfg, io.Discard) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("daemon did not stop")
		}
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	post := func(operation, token string) (int, string, error) {
		url := "http://127.0.0.1:" + strconv.Itoa(port) + "/internal/automation/" + operation
		request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"agentId":"missing","path":".tandem/scripts/check.ts"}`))
		if err != nil {
			return 0, "", err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(request)
		if err != nil {
			return 0, "", err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		return response.StatusCode, string(body), err
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, err := post("run", "wrong"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("daemon did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(cfg.TokenPath)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(raw))

	for _, operation := range []string{"run", "evaluate", "preapprove", "unregister"} {
		status, body, err := post(operation, token)
		if err != nil || status != http.StatusBadRequest || !strings.Contains(body, "no such agent") {
			t.Errorf("%s: status=%d body=%q err=%v, want the service's no such agent error", operation, status, body, err)
		}
	}
	if status, body, err := post("unregister", "wrong"); err != nil || status != http.StatusUnauthorized {
		t.Errorf("wrong token: status=%d body=%q err=%v", status, body, err)
	}
	if status, body, err := post("bogus", token); err != nil || status != http.StatusNotFound {
		t.Errorf("unknown operation: status=%d body=%q err=%v", status, body, err)
	}
}
