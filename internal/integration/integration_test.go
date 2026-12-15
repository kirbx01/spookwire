package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/capture"
	"github.com/kirbx01/spookwire/internal/compare"
	"github.com/kirbx01/spookwire/internal/proxy"
	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/replay"
	"github.com/kirbx01/spookwire/internal/report"
	"github.com/kirbx01/spookwire/internal/storage"
)

func api(version string) http.Handler {
	v2 := version == "v2"
	writeJSON := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if v2 && id == "2" {
			writeJSON(w, http.StatusOK, `{"id":2,"name":"User 2"}`)
			return
		}
		if id == "2" {
			writeJSON(w, http.StatusOK, `{"id":2,"name":"User 2","email":"u2@example.com"}`)
			return
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"id":%s,"name":"User %s"}`, id, id))
	})
	mux.HandleFunc("GET /stamp", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"value":"ok","generated_at":%q}`, time.Now().Format(time.RFC3339Nano)))
	})
	mux.HandleFunc("GET /legacy", func(w http.ResponseWriter, r *http.Request) {
		if v2 {
			writeJSON(w, http.StatusNotFound, `{"legacy":true}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"legacy":true}`)
	})
	mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, `{"id":1,"access_token":"fresh-token"}`)
	})
	return mux
}

func get(t *testing.T, base, path string, headers map[string]string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

func TestCaptureShadowAndReplayEndToEnd(t *testing.T) {
	v1 := httptest.NewServer(api("v1"))
	defer v1.Close()
	v2 := httptest.NewServer(api("v2"))
	defer v2.Close()

	store, err := storage.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	redactor := redaction.Default()
	compareOpts := compare.Options{
		IgnorePaths:    []string{"generated_at"},
		CompareHeaders: []string{"Content-Type"},
	}
	shadowReplayer, err := replay.New(replay.Options{
		Target:      v2.URL,
		Concurrency: 2,
		Timeout:     5 * time.Second,
		Compare:     compareOpts,
		Redactor:    redactor,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer shadowReplayer.Close()

	runID, err := store.CreateRun(ctx, "shadow", v2.URL)
	if err != nil {
		t.Fatal(err)
	}
	agg := report.NewAggregator()
	pipeline, err := capture.New(capture.Options{
		Store:      store,
		Redactor:   redactor,
		SampleRate: 1,
		Workers:    2,
		QueueSize:  64,
		Shadow:     replay.NewShadow(shadowReplayer, store, runID, agg),
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline.Start()

	upstream, err := url.Parse(v1.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := proxy.New(proxy.Options{
		Upstream:        upstream,
		Sink:            pipeline,
		MaxRequestBytes: 1 << 20,
		MaxCaptureBytes: 1 << 20,
		UpstreamTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(handler)
	defer px.Close()

	admin := httptest.NewServer(proxy.NewAdmin(proxy.AdminOptions{
		Pinger:     store,
		Stats:      pipeline,
		Shadow:     agg,
		ShadowMeta: report.Meta{RunID: runID, Kind: "shadow", Target: v2.URL},
		Started:    time.Now(),
	}))
	defer admin.Close()

	auth := map[string]string{"Authorization": "Bearer live-secret"}
	get(t, px.URL, "/users/1", auth)
	get(t, px.URL, "/users/2", auth)
	get(t, px.URL, "/stamp", auth)
	get(t, px.URL, "/legacy", auth)
	resp, err := http.Post(px.URL+"/orders", "application/json", strings.NewReader(`{"item":"widget","password":"hunter2"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	closeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pipeline.Close(closeCtx); err != nil {
		t.Fatal(err)
	}

	stats := pipeline.Stats()
	if stats.Received != 5 || stats.Stored != 5 || stats.Dropped != 0 || stats.StoreErrors != 0 || stats.ShadowObserved != 5 || stats.ShadowErrors != 0 {
		t.Fatalf("unexpected pipeline stats: %+v", stats)
	}

	captures, err := store.ListCaptures(ctx, storage.Filter{Bodies: true})
	if err != nil || len(captures) != 5 {
		t.Fatalf("captures = %d, %v", len(captures), err)
	}
	for _, c := range captures {
		dump := string(c.RequestBody) + string(c.ResponseBody)
		for _, vs := range c.RequestHeaders {
			dump += strings.Join(vs, "")
		}
		for _, secret := range []string{"live-secret", "hunter2", "fresh-token"} {
			if strings.Contains(dump, secret) {
				t.Fatalf("capture %d persisted secret %q", c.ID, secret)
			}
		}
	}

	rep := agg.Report(report.Meta{RunID: runID, Kind: "shadow", Target: v2.URL})
	s := rep.Summary
	if s.Total != 4 || s.Skipped != 1 || s.Failed != 0 {
		t.Fatalf("unexpected shadow totals: %+v", s)
	}
	if s.StatusMismatches != 1 || s.ResponseDiffs != 1 {
		t.Fatalf("unexpected shadow classification: %+v", s)
	}
	if !rep.HasRegressions() {
		t.Fatal("regressions must be detected")
	}
	var users *report.Endpoint
	for i := range rep.Endpoints {
		if rep.Endpoints[i].Endpoint == "GET /users/{id}" {
			users = &rep.Endpoints[i]
		}
	}
	if users == nil || users.Total != 2 || users.ResponseDiffs != 1 {
		t.Fatalf("unexpected users endpoint: %+v", users)
	}

	persisted, err := store.ListResults(ctx, runID)
	if err != nil || len(persisted) != 4 {
		t.Fatalf("persisted results = %d, %v", len(persisted), err)
	}

	metricsResp, err := http.Get(admin.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	var metrics struct {
		Capture capture.Stats  `json:"capture"`
		Shadow  *report.Report `json:"shadow"`
	}
	if err := json.NewDecoder(metricsResp.Body).Decode(&metrics); err != nil {
		t.Fatal(err)
	}
	metricsResp.Body.Close()
	if metrics.Capture.Stored != 5 || metrics.Shadow == nil || metrics.Shadow.Summary.Total != 4 {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}

	offlineReplayer, err := replay.New(replay.Options{
		Target:      v2.URL,
		Concurrency: 2,
		Timeout:     5 * time.Second,
		Compare:     compareOpts,
		Redactor:    redactor,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer offlineReplayer.Close()
	outcome := offlineReplayer.Run(ctx, captures, nil)
	if len(outcome.Results) != 4 || outcome.Skipped != 1 {
		t.Fatalf("unexpected offline outcome: results=%d skipped=%d", len(outcome.Results), outcome.Skipped)
	}
	offline := report.Build(report.Meta{Kind: "replay", Target: v2.URL}, outcome.Results, outcome.Skipped)
	if offline.Summary.StatusMismatches != s.StatusMismatches || offline.Summary.ResponseDiffs != s.ResponseDiffs {
		t.Fatalf("offline replay disagrees with shadow: %+v vs %+v", offline.Summary, s)
	}

	cleanReplayer, err := replay.New(replay.Options{
		Target:      v1.URL,
		Concurrency: 2,
		Timeout:     5 * time.Second,
		Compare:     compareOpts,
		Redactor:    redactor,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanReplayer.Close()
	clean := cleanReplayer.Run(ctx, captures, nil)
	cleanReport := report.Build(report.Meta{Kind: "replay", Target: v1.URL}, clean.Results, clean.Skipped)
	if cleanReport.HasRegressions() {
		t.Fatalf("replaying against the baseline itself must be clean: %+v", cleanReport.Summary)
	}
}

// TestStoredCapturesSurviveReopenAndReplay verifies that a capture can be
// persisted, redacted, reopened from SQLite, replayed, and reported without
// relying on in-memory state shared between components.
func TestStoredCapturesSurviveReopenAndReplay(t *testing.T) {
	baseline := httptest.NewServer(api("v1"))
	defer baseline.Close()
	candidate := httptest.NewServer(api("v2"))
	defer candidate.Close()

	dbPath := filepath.Join(t.TempDir(), "reopen.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	redactor := redaction.Default()
	capturePipeline, err := capture.New(capture.Options{
		Store: store, Redactor: redactor, SampleRate: 1, Workers: 1, QueueSize: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	capturePipeline.Start()

	upstream, err := url.Parse(baseline.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyHandler, err := proxy.New(proxy.Options{
		Upstream: upstream, Sink: capturePipeline,
		MaxRequestBytes: 1 << 20, MaxCaptureBytes: 1 << 20,
		UpstreamTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := httptest.NewServer(proxyHandler)
	resp, err := http.Post(proxyServer.URL+"/orders", "application/json", strings.NewReader(`{"password":"persisted-secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	proxyServer.Close()

	closeCtx, closeCancel := context.WithTimeout(ctx, 2*time.Second)
	defer closeCancel()
	if err := capturePipeline.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	captures, err := store.ListCaptures(ctx, storage.Filter{Bodies: true})
	if err != nil || len(captures) != 1 {
		t.Fatalf("reopened captures = %d, %v", len(captures), err)
	}
	if strings.Contains(string(captures[0].RequestBody), "persisted-secret") {
		t.Fatal("secret survived the capture-to-storage redaction path")
	}

	replayer, err := replay.New(replay.Options{
		Target: candidate.URL, Concurrency: 1, Timeout: 2 * time.Second, AllowUnsafe: true,
		Compare: compare.Options{CompareHeaders: []string{"Content-Type"}}, Redactor: redactor,
		SecretLookup: func(name string) (string, bool) {
			if name == "PASSWORD" {
				return "persisted-secret", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer replayer.Close()
	outcome := replayer.Run(ctx, captures, nil)
	if len(outcome.Results) != 1 || outcome.Results[0].Error != "" {
		t.Fatalf("unexpected replay outcome: %+v", outcome)
	}

	reportRunID, err := store.CreateRun(ctx, "replay", candidate.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveResults(ctx, reportRunID, outcome.Results); err != nil {
		t.Fatal(err)
	}
	persisted, err := store.ListResults(ctx, reportRunID)
	if err != nil || len(persisted) != 1 {
		t.Fatalf("persisted replay results = %d, %v", len(persisted), err)
	}
	built := report.Build(report.Meta{Kind: "replay", Target: candidate.URL, RunID: reportRunID}, outcome.Results, outcome.Skipped)
	if built.Summary.Total != 1 {
		t.Fatalf("unexpected report: %+v", built.Summary)
	}
}

// TestProxyPreservesLiveTrafficWhenShadowFails verifies that a shadow
// processing failure cannot change the original upstream response or prevent
// the redacted capture from reaching SQLite.
type failingShadowIntegration struct{}

func (failingShadowIntegration) Observe(context.Context, storage.Capture) error {
	return fmt.Errorf("shadow unavailable")
}

func TestProxyPreservesLiveTrafficWhenShadowFails(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream", "preserved")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"source":"original"}`)
	}))
	defer upstream.Close()

	store, err := storage.Open(filepath.Join(t.TempDir(), "proxy-failure.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pipeline, err := capture.New(capture.Options{
		Store: store, Redactor: redaction.Default(), SampleRate: 1,
		Workers: 1, QueueSize: 8, Shadow: failingShadowIntegration{},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline.Start()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	h, err := proxy.New(proxy.Options{
		Upstream: u, Sink: pipeline, MaxRequestBytes: 1 << 20,
		MaxCaptureBytes: 1 << 20, UpstreamTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL+"/orders?token=secret-query", strings.NewReader(`{"password":"secret-body"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret-header")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted || resp.Header.Get("X-Upstream") != "preserved" || string(body) != `{"source":"original"}` {
		t.Fatalf("live response changed: status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Upstream"), body)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := pipeline.Close(closeCtx); err != nil {
		t.Fatal(err)
	}
	stats := pipeline.Stats()
	if stats.Stored != 1 || stats.ShadowErrors != 1 {
		t.Fatalf("unexpected capture/shadow stats: %+v", stats)
	}
	captures, err := store.ListCaptures(context.Background(), storage.Filter{Bodies: true})
	if err != nil || len(captures) != 1 {
		t.Fatalf("captures=%d err=%v", len(captures), err)
	}
	dump := string(captures[0].RequestBody) + captures[0].Query + strings.Join(captures[0].RequestHeaders.Values("Authorization"), "")
	for _, secret := range []string{"secret-query", "secret-body", "secret-header"} {
		if strings.Contains(dump, secret) {
			t.Fatalf("captured data contains secret %q", secret)
		}
	}
}
