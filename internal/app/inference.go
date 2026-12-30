package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/aiguy110/tandem/internal/inference"
)

const inferenceUsage = `usage: tandem inference key list
       tandem inference key create NAME
       tandem inference key revoke NAME

A key lets a tool outside Tandem call this daemon's OpenAI-compatible routes
(/v1/models, /v1/embeddings, /v1/chat/completions, /v1/systemone). create prints the key
once; Tandem keeps only its hash.`

// runInference manages named inference keys on the running daemon.
func runInference(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "key" {
		fmt.Fprintln(stderr, inferenceUsage)
		return 2
	}
	var (
		method = http.MethodGet
		query  = ""
		body   any
	)
	switch {
	case args[1] == "list" && len(args) == 2:
	case args[1] == "create" && len(args) == 3:
		method, body = http.MethodPost, map[string]string{"name": args[2]}
	case args[1] == "revoke" && len(args) == 3:
		method, query = http.MethodDelete, "?name="+url.QueryEscape(args[2])
	default:
		fmt.Fprintln(stderr, inferenceUsage)
		return 2
	}
	raw, err := callDaemon(method, inference.KeysAdminPath+query, body)
	if err != nil {
		fmt.Fprintf(stderr, "inference key %s: %v\n", args[1], err)
		return 1
	}
	switch args[1] {
	case "list":
		var resp struct {
			Keys []inference.KeyInfo `json:"keys"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			fmt.Fprintf(stderr, "inference key list: %v\n", err)
			return 1
		}
		if len(resp.Keys) == 0 {
			fmt.Fprintln(stdout, "no inference keys")
		}
		for _, k := range resp.Keys {
			fmt.Fprintf(stdout, "%s\tcreated=%s\tlast used=%s\n", k.Name, k.CreatedAt, orNone(k.LastUsedAt))
		}
	case "create":
		var resp struct {
			Key    inference.KeyInfo `json:"key"`
			Secret string            `json:"secret"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			fmt.Fprintf(stderr, "inference key create: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "inference key %s created\n", resp.Key.Name)
		fmt.Fprintf(stdout, "key (shown once): %s\n", resp.Secret)
	case "revoke":
		fmt.Fprintf(stdout, "inference key %s revoked\n", args[2])
	}
	return 0
}
