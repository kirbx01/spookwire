package replay_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
	"github.com/kirbx01/spookwire/internal/redaction"
	"github.com/kirbx01/spookwire/internal/replay"
	"github.com/kirbx01/spookwire/internal/report"
	"github.com/kirbx01/spookwire/internal/storage"
)

func jsonServer(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

func baseline(id int64, method, path string, status int, body string) storage.Capture {
	return storage.Capture{
		ID:              id,
		Method:          method,
		Path:            path,
		Status:          status,
		RequestHeaders:  http.Header{"Accept": {"application/json"}},
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
		ResponseBody:    []byte(body),
		Latency:         time.Millisecond,
	}
}

func newReplayer(t *testing.T, target string, mod func(*replay.Options)) *replay.Replayer {
	t.Helper()
	opts := replay.Options{
		Target:      target,
		Concurrency: 2,
		Timeout:     5 * time.Second,
		Compare:     compare.Options{CompareHeaders: []string{"Content-Type"}},
	}
	if mod != nil {
		mod(&opts)
	}
	r, err := replay.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func TestReplayClassifiesDifferences(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		ignore    []string
		wantNone  bool
		wantFmt   bool
		wantDiff  bool
		wantState bool
	}{
		{name: "identical", status: 200, body: `{"id":1,"name":"ada"}`, wantNone: true},
		{name: "formatting only", status: 200, body: "{ \"name\": \"ada\",\n \"id\": 1 }", wantNone: true},
		{name: "semantic change", status: 200, body: `{"id":1,"name":"grace"}`, wantDiff: true},
		{name: "status mismatch", status: 500, body: `{"id":1,"name":"ada"}`, wantState: true},
		{name: "ignored field", status: 200, body: `{"id":1,"name":"grace"}`, ignore: []string{"name"}, wantNone: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := jsonServer(tc.status, tc.body)
			defer srv.Close()
			r := newReplayer(t, srv.URL, func(o *replay.Options) { o.Compare.IgnorePaths = tc.ignore })

			res := r.Do(context.Background(), baseline(1, "GET", "/users/1", 200, `{"id":1,"name":"ada"}`))

			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			if res.CandidateStatus != tc.status || res.BaselineStatus != 200 {
				t.Fatalf("statuses = %d/%d", res.BaselineStatus, res.CandidateStatus)
			}
			if tc.wantNone && !res.Diff.Empty() {
				t.Fatalf("expected no differences: %+v", res.Diff.Differences)
			}
			if tc.wantFmt && !res.Diff.FormattingOnly() {
				t.Fatalf("expected formatting-only: %+v", res.Diff.Differences)
			}
			if tc.wantDiff && !res.Diff.ResponseDiff() {
				t.Fatalf("expected response diff: %+v", res.Diff.Differences)
			}
			if tc.wantState && !res.Diff.StatusMismatch() {
				t.Fatalf("expected status mismatch: %+v", res.Diff.Differences)
			}
		})
	}
}

func TestReplayRedactsLiveResponseBeforeComparing(t *testing.T) {
	srv := jsonServer(200, `{"token":"live-secret","name":"ada"}`)
	defer srv.Close()
	r := newReplayer(t, srv.URL, func(o *replay.Options) { o.Redactor = redaction.Default() })
	res := r.Do(context.Background(), baseline(1, "GET", "/me", 200, `{"name":"ada","token":"[REDACTED]"}`))
	if !res.Diff.Empty() {
		t.Fatalf("redacted fields must compare equal: %+v", res.Diff.Differences)
	}
}

func TestReplaySkipsMutatingMethodsUnlessEnabled(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	captures := []storage.Capture{
		baseline(1, "GET", "/a", 201, ""),
		baseline(2, "POST", "/a", 201, ""),
		baseline(3, "DELETE", "/a", 201, ""),
	}

	out := newReplayer(t, srv.URL, nil).Run(context.Background(), captures, nil)
	if len(out.Results) != 1 || out.Skipped != 2 || hits.Load() != 1 {
		t.Fatalf("safe defaults violated: results=%d skipped=%d hits=%d", len(out.Results), out.Skipped, hits.Load())
	}

	hits.Store(0)
	out = newReplayer(t, srv.URL, func(o *replay.Options) { o.AllowUnsafe = true }).Run(context.Background(), captures, nil)
	if len(out.Results) != 3 || out.Skipped != 0 || hits.Load() != 3 {
		t.Fatalf("opt-in failed: results=%d skipped=%d hits=%d", len(out.Results), out.Skipped, hits.Load())
	}
}

func TestReplaySkipsTruncatedRequestBodies(t *testing.T) {
	srv := jsonServer(200, `{}`)
	defer srv.Close()
	c := baseline(1, "GET", "/a", 200, `{}`)
	c.RequestTruncated = true
	out := newReplayer(t, srv.URL, nil).Run(context.Background(), []storage.Capture{c}, nil)
	if len(out.Results) != 0 || out.Skipped != 1 {
		t.Fatalf("unexpected outcome: %+v", out)
	}
}

func TestReplaySkipsTruncatedCaptureBodies(t *testing.T) {
	r, err := replay.New(replay.Options{Target: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	request := storage.Capture{Method: http.MethodGet, RequestTruncated: true}
	response := storage.Capture{Method: http.MethodGet, ResponseTruncated: true}
	if r.Skip(request) != "request body was truncated at capture time" {
		t.Fatalf("request skip = %q", r.Skip(request))
	}
	if r.Skip(response) != "response body was truncated at capture time" {
		t.Fatalf("response skip = %q", r.Skip(response))
	}
}

func TestReplayNeverForwardsCapturedCredentials(t *testing.T) {
	var mu sync.Mutex
	var seen http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
	}))
	defer srv.Close()

	c := baseline(7, "GET", "/a", 200, "")
	c.RequestHeaders = http.Header{
		"Authorization":   {"Bearer real-token"},
		"Cookie":          {"sid=real"},
		"X-Api-Key":       {"real-key"},
		"X-Masked":        {redaction.Mask},
		"X-Custom":        {"keep"},
		"X-Forwarded-For": {"1.2.3.4"},
	}

	newReplayer(t, srv.URL, nil).Do(context.Background(), c)
	mu.Lock()
	got := seen
	mu.Unlock()
	for _, h := range []string{"Authorization", "Cookie", "X-Api-Key", "X-Masked", "X-Forwarded-For"} {
		if got.Get(h) != "" {
			t.Fatalf("header %s was forwarded: %v", h, got)
		}
	}
	if got.Get("X-Custom") != "keep" || got.Get(replay.ReplayHeader) != "7" {
		t.Fatalf("expected headers missing: %v", got)
	}

	explicit := http.Header{"Authorization": {"Bearer target-token"}}
	newReplayer(t, srv.URL, func(o *replay.Options) { o.Headers = explicit }).Do(context.Background(), c)
	mu.Lock()
	got = seen
	mu.Unlock()
	if got.Get("Authorization") != "Bearer target-token" {
		t.Fatalf("explicit header not sent: %v", got)
	}
	if got.Get("Cookie") != "" {
		t.Fatal("cookie leaked alongside explicit header")
	}
}

func TestReplayRespectsConcurrencyLimit(t *testing.T) {
	var inflight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inflight.Add(-1)
	}))
	defer srv.Close()
	var captures []storage.Capture
	for i := 1; i <= 24; i++ {
		captures = append(captures, baseline(int64(i), "GET", fmt.Sprintf("/n/%d", i), 200, ""))
	}
	var progressCalls atomic.Int32
	out := newReplayer(t, srv.URL, func(o *replay.Options) { o.Concurrency = 3 }).Run(context.Background(), captures, func(done, total int) {
		progressCalls.Add(1)
	})
	if len(out.Results) != 24 || out.Interrupted {
		t.Fatalf("unexpected outcome: results=%d interrupted=%v", len(out.Results), out.Interrupted)
	}
	if peak.Load() > 3 || peak.Load() < 2 {
		t.Fatalf("peak concurrency = %d, want between 2 and 3", peak.Load())
	}
	if progressCalls.Load() != 24 {
		t.Fatalf("progress calls = %d", progressCalls.Load())
	}
}

func TestReplayRateLimit(t *testing.T) {
	srv := jsonServer(200, `{}`)
	defer srv.Close()
	var captures []storage.Capture
	for i := 1; i <= 6; i++ {
		captures = append(captures, baseline(int64(i), "GET", "/r", 200, `{}`))
	}
	start := time.Now()
	out := newReplayer(t, srv.URL, func(o *replay.Options) { o.Rate = 20; o.Concurrency = 6 }).Run(context.Background(), captures, nil)
	elapsed := time.Since(start)
	if len(out.Results) != 6 {
		t.Fatalf("results = %d", len(out.Results))
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("6 requests at 20/s finished in %s, rate limit not applied", elapsed)
	}
}

func TestReplayCancellationStopsEarly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(40 * time.Millisecond)
	}))
	defer srv.Close()
	var captures []storage.Capture
	for i := 1; i <= 100; i++ {
		captures = append(captures, baseline(int64(i), "GET", "/c", 200, ""))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	out := newReplayer(t, srv.URL, func(o *replay.Options) { o.Concurrency = 1 }).Run(ctx, captures, nil)

	if !out.Interrupted {
		t.Fatal("expected interrupted outcome")
	}
	if len(out.Results) == 0 || len(out.Results) >= 100 {
		t.Fatalf("results = %d, want partial", len(out.Results))
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("cancellation took %s", time.Since(start))
	}
	for _, res := range out.Results {
		if res.Error != "" {
			t.Fatalf("cancelled requests must not be reported as failures: %+v", res)
		}
	}
}

func TestReplayTimeoutIsReportedAsFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	r := newReplayer(t, srv.URL, func(o *replay.Options) { o.Timeout = 100 * time.Millisecond })
	start := time.Now()
	res := r.Do(context.Background(), baseline(1, "GET", "/slow", 200, ""))
	if res.Error == "" {
		t.Fatal("expected a timeout error")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}
}

func TestReplayOversizedResponsePreservesStatusAndDuration(t *testing.T) {
	srv := jsonServer(http.StatusCreated, `{"payload":"too-large"}`)
	defer srv.Close()
	r := newReplayer(t, srv.URL, func(o *replay.Options) { o.MaxBodyBytes = 4 })

	res := r.Do(context.Background(), baseline(1, "GET", "/large", http.StatusCreated, ""))
	if res.Error == "" {
		t.Fatal("expected oversized response failure")
	}
	if res.CandidateStatus != http.StatusCreated {
		t.Fatalf("candidate status = %d, want %d", res.CandidateStatus, http.StatusCreated)
	}
	if res.CandidateLatency <= 0 {
		t.Fatal("candidate duration was not recorded for an oversized response")
	}
}

func TestReplayHandlesTruncatedAndEmptyResponses(t *testing.T) {
	t.Run("truncated response is a read error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "20")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("short"))
		}))
		defer srv.Close()
		res := newReplayer(t, srv.URL, nil).Do(context.Background(), baseline(1, "GET", "/truncated", 200, ""))
		if res.Error == "" {
			t.Fatal("truncated response was not reported as an error")
		}
		if res.CandidateStatus != http.StatusBadGateway || res.CandidateLatency <= 0 {
			t.Fatalf("truncated response metadata was lost: status=%d latency=%s", res.CandidateStatus, res.CandidateLatency)
		}
		if !res.Diff.Empty() {
			t.Fatal("failed response read must not be classified as an API difference")
		}
	})

	t.Run("empty response compares normally", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		res := newReplayer(t, srv.URL, nil).Do(context.Background(), baseline(2, "GET", "/empty", http.StatusOK, ""))
		if res.Error != "" || res.CandidateStatus != http.StatusOK || !res.Diff.Empty() {
			t.Fatalf("unexpected empty response result: status=%d error=%q diff=%+v", res.CandidateStatus, res.Error, res.Diff.Differences)
		}
	})
}

func TestReplayUnreachableTargetIsFailure(t *testing.T) {
	srv := jsonServer(200, `{}`)
	target := srv.URL
	srv.Close()
	res := newReplayer(t, target, nil).Do(context.Background(), baseline(1, "GET", "/x", 200, `{}`))
	if res.Error == "" {
		t.Fatal("expected a connection error")
	}
}

func TestReplayDoesNotFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	res := newReplayer(t, srv.URL, nil).Do(context.Background(), baseline(1, "GET", "/x", 302, ""))
	if res.CandidateStatus != http.StatusFound || res.Diff.StatusMismatch() {
		t.Fatalf("redirect should be compared as-is: %+v", res)
	}
}

func TestReplayPreservesQueryAndBody(t *testing.T) {
	var mu sync.Mutex
	var gotURI, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(strings.Builder)
		b := make([]byte, 64)
		for {
			n, err := r.Body.Read(b)
			buf.Write(b[:n])
			if err != nil {
				break
			}
		}
		mu.Lock()
		gotURI, gotBody = r.RequestURI, buf.String()
		mu.Unlock()
	}))
	defer srv.Close()
	c := baseline(1, "POST", "/items/a%2Fb", 200, "")
	c.Query = "x=1&y=2"
	c.RequestBody = []byte(`{"k":"v"}`)
	newReplayer(t, srv.URL, func(o *replay.Options) { o.AllowUnsafe = true }).Do(context.Background(), c)
	mu.Lock()
	defer mu.Unlock()
	if gotURI != "/items/a%2Fb?x=1&y=2" || gotBody != `{"k":"v"}` {
		t.Fatalf("uri=%q body=%q", gotURI, gotBody)
	}
}

func TestShadowObservePersistsAndAggregates(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	runID, err := store.CreateRun(ctx, "shadow", "http://shadow")
	if err != nil {
		t.Fatal(err)
	}
	srv := jsonServer(200, `{"id":1,"name":"grace"}`)
	defer srv.Close()
	agg := report.NewAggregator()
	shadow := replay.NewShadow(newReplayer(t, srv.URL, nil), store, runID, agg)

	if err := shadow.Observe(ctx, baseline(1, "GET", "/users/1", 200, `{"id":1,"name":"ada"}`)); err != nil {
		t.Fatal(err)
	}
	if err := shadow.Observe(ctx, baseline(2, "POST", "/users", 201, `{}`)); err != nil {
		t.Fatal(err)
	}

	results, err := store.ListResults(ctx, runID)
	if err != nil || len(results) != 1 || !results[0].Diff.ResponseDiff() {
		t.Fatalf("results = %+v, %v", results, err)
	}
	rep := agg.Report(report.Meta{RunID: runID, Kind: "shadow"})
	if rep.Summary.Total != 1 || rep.Summary.ResponseDiffs != 1 || rep.Summary.Skipped != 1 {
		t.Fatalf("unexpected summary: %+v", rep.Summary)
	}
}

func TestNewRejectsInvalidTarget(t *testing.T) {
	for _, target := range []string{"", "localhost", "ftp://x"} {
		if _, err := replay.New(replay.Options{Target: target}); err == nil {
			t.Fatalf("expected error for %q", target)
		}
	}
	if _, err := replay.New(replay.Options{Target: "http://x", Rate: -1}); err == nil {
		t.Fatal("expected error for negative rate")
	}
}

func TestReplayOutcomeMatrixBuildsReport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/match":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Version", "candidate")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"id":1,"name":"ada"}`)
		case "/status":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"id":1,"name":"ada"}`)
		case "/body":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"id":1,"name":"grace"}`)
		case "/timeout":
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer server.Close()

	r := newReplayer(t, server.URL, func(o *replay.Options) {
		o.Timeout = 30 * time.Millisecond
		o.Concurrency = 2
		o.Compare = compare.Options{CompareHeaders: []string{"Content-Type", "X-Version"}}
	})
	captures := []storage.Capture{
		baseline(1, "GET", "/match", 200, `{"id":1,"name":"ada"}`),
		baseline(2, "GET", "/status", 200, `{"id":1,"name":"ada"}`),
		baseline(3, "GET", "/body", 200, `{"id":1,"name":"ada"}`),
		baseline(4, "GET", "/timeout", 200, `{}`),
		baseline(5, "GET", "/unreachable", 200, `{}`),
	}
	outcome := r.Run(context.Background(), captures, nil)
	if len(outcome.Results) != len(captures) {
		t.Fatalf("results=%d want=%d", len(outcome.Results), len(captures))
	}
	rep := report.Build(report.Meta{Kind: "replay", Target: server.URL}, outcome.Results, outcome.Skipped)
	if rep.Summary.Total != len(captures) || !rep.HasRegressions() {
		t.Fatalf("unexpected outcome report: %+v", rep.Summary)
	}
}

func TestReplayResolvesRuntimePlaceholders(t *testing.T) {
	secretSeen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		secretSeen <- r.Header.Get("Authorization") + "|" + r.URL.RawQuery + "|" + string(body)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	r, err := replay.New(replay.Options{Target: srv.URL, MaxBodyBytes: 1024, SecretLookup: func(name string) (string, bool) {
		if name == "API_TOKEN" {
			return "runtime-token", true
		}
		if name == "PASSWORD" {
			return "runtime-password", true
		}
		return "", false
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	capture := storage.Capture{ID: 1, Method: http.MethodPost, Path: "/submit", Query: "token={{secret:API_TOKEN}}", RequestHeaders: http.Header{"Authorization": []string{redaction.Placeholder("Authorization")}}, RequestBody: []byte(`{"password":"{{secret:PASSWORD}}"}`)}
	res := r.Do(context.Background(), capture)
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	seen := <-secretSeen
	if !strings.Contains(seen, "runtime-token") || !strings.Contains(seen, "runtime-password") {
		t.Fatalf("runtime secrets were not substituted: %q", seen)
	}
}

func TestReplayMissingPlaceholderFailsWithoutSecretLeak(t *testing.T) {
	r, err := replay.New(replay.Options{Target: "http://127.0.0.1:1", SecretLookup: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	capture := storage.Capture{ID: 2, Method: http.MethodPost, Path: "/submit", RequestBody: []byte(`{"password":"{{secret:MISSING_TOKEN}}"}`)}
	res := r.Do(context.Background(), capture)
	if res.Error == "" || !strings.Contains(res.Error, "missing runtime secret") {
		t.Fatalf("unexpected error: %q", res.Error)
	}
	if strings.Contains(res.Error, "runtime") && strings.Contains(res.Error, "secret") && strings.Contains(res.Error, "MISSING_TOKEN") == false {
		t.Fatal("unexpected secret-like error")
	}
}
