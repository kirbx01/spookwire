package storage_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
	"github.com/kirbx01/spookwire/internal/storage"
)

func openStore(t *testing.T) (*storage.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gw.db")
	s, err := storage.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func sample(method, path string, status int) *storage.Capture {
	return &storage.Capture{
		RequestID:       "rid",
		CapturedAt:      time.Now(),
		Method:          method,
		Host:            "example.test",
		Path:            path,
		Query:           "a=1",
		RequestHeaders:  http.Header{"Accept": {"application/json"}},
		RequestBody:     []byte(`{"x":1}`),
		Status:          status,
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
		ResponseBody:    []byte(`{"ok":true}`),
		Latency:         12 * time.Millisecond,
	}
}

func TestSaveAndGetCapture(t *testing.T) {
	s, _ := openStore(t)
	ctx := context.Background()
	in := sample("POST", "/users", 201)
	in.RequestTruncated = true
	in.Error = "boom"
	id, err := s.SaveCapture(ctx, in)
	if err != nil || id == 0 || in.ID != id {
		t.Fatalf("save: id=%d err=%v", id, err)
	}
	got, err := s.GetCapture(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.Path != "/users" || got.Query != "a=1" || got.Status != 201 {
		t.Fatalf("unexpected capture: %+v", got)
	}
	if string(got.RequestBody) != `{"x":1}` || string(got.ResponseBody) != `{"ok":true}` {
		t.Fatalf("bodies lost: %+v", got)
	}
	if got.RequestHeaders.Get("Accept") != "application/json" || got.ResponseHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("headers lost: %+v", got)
	}
	if got.Latency != 12*time.Millisecond || !got.RequestTruncated || got.ResponseTruncated || got.Error != "boom" {
		t.Fatalf("scalar fields lost: %+v", got)
	}
}

func TestGetCaptureNotFound(t *testing.T) {
	s, _ := openStore(t)
	if _, err := s.GetCapture(context.Background(), 999); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestListCapturesFilters(t *testing.T) {
	s, _ := openStore(t)
	ctx := context.Background()
	for _, c := range []*storage.Capture{
		sample("GET", "/users/1", 200),
		sample("GET", "/users/2", 404),
		sample("POST", "/users", 201),
		sample("GET", "/orders", 200),
		sample("GET", "/we_ird%name", 200),
		sample("GET", "/weXirdZname", 200),
	} {
		if _, err := s.SaveCapture(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name   string
		filter storage.Filter
		want   int
	}{
		{"all", storage.Filter{}, 6},
		{"method", storage.Filter{Method: "get"}, 5},
		{"exact path", storage.Filter{Path: "/orders"}, 1},
		{"glob path", storage.Filter{Path: "/users/*"}, 2},
		{"escaped underscore and percent", storage.Filter{Path: "/we_ird%n*"}, 1},
		{"status", storage.Filter{Status: 404}, 1},
		{"method and path", storage.Filter{Method: "GET", Path: "/users/*"}, 2},
		{"limit", storage.Filter{Limit: 2}, 2},
		{"offset", storage.Filter{Limit: 10, Offset: 3}, 3},
		{"since future", storage.Filter{Since: time.Now().Add(time.Hour)}, 0},
	}
	for _, tc := range cases {
		got, err := s.ListCaptures(ctx, tc.filter)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(got) != tc.want {
			t.Fatalf("%s: got %d captures, want %d", tc.name, len(got), tc.want)
		}
	}

	n, err := s.CountCaptures(ctx, storage.Filter{Method: "GET"})
	if err != nil || n != 5 {
		t.Fatalf("count = %d, %v", n, err)
	}

	desc, err := s.ListCaptures(ctx, storage.Filter{Desc: true})
	if err != nil || desc[0].ID < desc[len(desc)-1].ID {
		t.Fatalf("expected newest first: %v %v", desc, err)
	}

	noBodies, err := s.ListCaptures(ctx, storage.Filter{})
	if err != nil || len(noBodies[0].ResponseBody) != 0 {
		t.Fatalf("bodies should be omitted by default: %v", err)
	}
	withBodies, err := s.ListCaptures(ctx, storage.Filter{Bodies: true})
	if err != nil || len(withBodies[0].ResponseBody) == 0 {
		t.Fatalf("bodies should be present when requested: %v", err)
	}
}

func TestReopenKeepsDataAndMigrationsAreIdempotent(t *testing.T) {
	s, path := openStore(t)
	ctx := context.Background()
	if _, err := s.SaveCapture(ctx, sample("GET", "/a", 200)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	n, err := reopened.CountCaptures(ctx, storage.Filter{})
	if err != nil || n != 1 {
		t.Fatalf("count after reopen = %d, %v", n, err)
	}
}

func TestConcurrentWrites(t *testing.T) {
	s, _ := openStore(t)
	ctx := context.Background()
	const writers, perWriter = 16, 10
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if _, err := s.SaveCapture(ctx, sample("GET", fmt.Sprintf("/w%d/%d", w, i), 200)); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
	n, err := s.CountCaptures(ctx, storage.Filter{})
	if err != nil || n != writers*perWriter {
		t.Fatalf("count = %d, %v", n, err)
	}
}

func TestRunsAndResults(t *testing.T) {
	s, _ := openStore(t)
	ctx := context.Background()
	runID, err := s.CreateRun(ctx, "replay", "http://target")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.GetRun(ctx, runID)
	if err != nil || run.Kind != "replay" || run.Target != "http://target" || !run.FinishedAt.IsZero() || len(run.Report) != 0 {
		t.Fatalf("unexpected run: %+v %v", run, err)
	}

	results := []storage.Result{
		{CaptureID: 1, Method: "GET", Path: "/a", BaselineStatus: 200, CandidateStatus: 500, BaselineLatency: time.Millisecond, CandidateLatency: 3 * time.Millisecond,
			Diff: compare.Diff{Differences: []compare.Difference{{Kind: compare.KindStatus, Change: compare.Changed, Baseline: "200", Candidate: "500", Semantic: true}}}},
		{CaptureID: 2, Method: "GET", Path: "/b", Error: "connection refused"},
	}
	if err := s.SaveResults(ctx, runID, results); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListResults(ctx, runID)
	if err != nil || len(got) != 2 {
		t.Fatalf("results = %v, %v", got, err)
	}
	if !got[0].Diff.StatusMismatch() || got[0].CandidateLatency != 3*time.Millisecond || got[1].Error != "connection refused" {
		t.Fatalf("unexpected results: %+v", got)
	}

	if err := s.FinishRun(ctx, runID, []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	run, err = s.GetRun(ctx, runID)
	if err != nil || run.FinishedAt.IsZero() || string(run.Report) != `{"ok":true}` {
		t.Fatalf("unexpected finished run: %+v %v", run, err)
	}

	runs, err := s.ListRuns(ctx, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v, %v", runs, err)
	}
	if _, err := s.GetRun(ctx, 999); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if err := s.FinishRun(ctx, 999, nil); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestReopenKeepsCapturesRunsAndResults(t *testing.T) {
	db := filepath.Join(t.TempDir(), "relations.db")
	ctx := context.Background()

	s, err := storage.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	capture := storage.Capture{RequestID: "persisted-run", CapturedAt: time.Now(), Method: "GET", Host: "api.test", Path: "/health", Status: 200, ResponseHeaders: http.Header{}, ResponseBody: []byte(`{}`), Latency: time.Millisecond}
	id, err := s.SaveCapture(ctx, &capture)
	if err != nil || id < 1 {
		t.Fatalf("save capture id=%d err=%v", id, err)
	}
	runID, err := s.CreateRun(ctx, "replay", "http://candidate")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResults(ctx, runID, []storage.Result{{RunID: runID, CaptureID: id, Method: "GET", Path: "/health", BaselineStatus: 200, CandidateStatus: 200}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = storage.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	captures, err := s.ListCaptures(ctx, storage.Filter{})
	if err != nil || len(captures) != 1 {
		t.Fatalf("captures=%d err=%v", len(captures), err)
	}
	runs, err := s.ListRuns(ctx, 100)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
	results, err := s.ListResults(ctx, runID)
	if err != nil || len(results) != 1 {
		t.Fatalf("results=%d err=%v", len(results), err)
	}
}
