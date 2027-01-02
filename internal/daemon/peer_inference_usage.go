package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/aiguy110/tandem/internal/store"
)

const brokerUsagePath = "/v1/usage/observed"

type usageReportKey struct{}

type peerUsageReport struct {
	linkID    string
	InstallID string `json:"installId"`
	App       string `json:"app"`
	Entries   []struct {
		At               int64   `json:"at"`
		Provider         string  `json:"provider"`
		Model            string  `json:"model"`
		Requests         int64   `json:"requests"`
		InputTokens      int64   `json:"inputTokens"`
		OutputTokens     int64   `json:"outputTokens"`
		CacheReadTokens  int64   `json:"cacheReadTokens"`
		CacheWriteTokens int64   `json:"cacheWriteTokens"`
		CostUSD          float64 `json:"costUsd"`
	} `json:"entries"`
}

// usageBroker sees the gateway's reports even when it uses an externally run
// broker. We count a report only after the broker accepts it and never copy a
// snapshot or other credentials into the ledger.
func usageBroker(db *store.Store, usageLink func(string) string) func(*url.URL) (*url.URL, func(), error) {
	return func(upstream *url.URL) (*url.URL, func(), error) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		proxy := &httputil.ReverseProxy{Rewrite: func(req *httputil.ProxyRequest) { req.SetURL(upstream) }}
		proxy.ModifyResponse = func(r *http.Response) error {
			report, _ := r.Request.Context().Value(usageReportKey{}).(*peerUsageReport)
			if report != nil && r.StatusCode >= 200 && r.StatusCode < 300 {
				recordPeerUsage(db, report.linkID, report)
			}
			return nil
		}
		srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == brokerUsagePath {
				body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
				if err != nil {
					http.Error(w, "Invalid broker usage report", http.StatusBadRequest)
					return
				}
				r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(body))
				var report peerUsageReport
				if json.Unmarshal(body, &report) == nil && report.App == "tandem-peer-inference" {
					report.linkID = usageLink(report.InstallID)
					if report.linkID != "" {
						r = r.WithContext(context.WithValue(r.Context(), usageReportKey{}, &report))
					}
				}
			}
			proxy.ServeHTTP(w, r)
		})}
		go srv.Serve(listener)
		return &url.URL{Scheme: "http", Host: listener.Addr().String()}, func() { srv.Close() }, nil
	}
}

func recordPeerUsage(db *store.Store, id string, report *peerUsageReport) {
	link, err := db.HostLink(id)
	if err != nil || link == nil {
		slog.Warn("Iroh inference usage has no host link", "link", id, "error", err)
		return
	}
	batch := make([]store.ObservedInferenceUsage, 0, len(report.Entries))
	for _, e := range report.Entries {
		if e.Requests <= 0 || e.Provider == "" || e.Model == "" || e.At <= 0 {
			continue
		}
		row := store.InferenceCall{
			Feature: "peer-inference", CallerHost: link.PeerHost, CallerKind: "peer", CallerID: id,
			Kind: "chat", Provider: e.Provider, RequestedModel: e.Model, StartedAt: e.At,
			InputTokens: &e.InputTokens, OutputTokens: &e.OutputTokens,
			CacheReadTokens: &e.CacheReadTokens, CacheWriteTokens: &e.CacheWriteTokens,
		}
		if e.CostUSD > 0 {
			row.CostUSD, row.CostSource = &e.CostUSD, "estimated"
		}
		batch = append(batch, store.ObservedInferenceUsage{Requests: e.Requests, InferenceCall: row})
	}
	if len(batch) == 0 {
		return
	}
	if err := db.SaveObservedInferenceUsage(batch); err != nil {
		slog.Error("Iroh inference usage not recorded", "link", id, "entries", len(batch), "error", err)
	}
}
