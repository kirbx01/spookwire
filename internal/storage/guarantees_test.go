package storage

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirbx01/spookwire/internal/compare"
)

func TestOpenEnablesWALMode(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "wal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var mode string
	if err := store.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal mode = %q, want WAL", mode)
	}
}

func TestOpenEnablesAndEnforcesForeignKeys(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "foreign-keys.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var enabled int
	if err := store.db.QueryRow(`PRAGMA foreign_keys`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 {
		t.Fatalf("foreign_keys = %d, want 1", enabled)
	}

	if _, err := store.SaveResult(context.Background(), &Result{RunID: 999, CaptureID: 1}); err == nil {
		t.Fatal("result referencing a missing run was accepted")
	}
}

func TestReplayResultsPersistAfterReopeningDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay-results.db")
	ctx := context.Background()
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := store.CreateRun(ctx, "replay", "http://candidate")
	if err != nil {
		t.Fatal(err)
	}
	want := Result{
		RunID:            runID,
		CaptureID:        17,
		Method:           "GET",
		Path:             "/items",
		BaselineStatus:   200,
		CandidateStatus:  503,
		BaselineLatency:  12 * time.Millisecond,
		CandidateLatency: 25 * time.Millisecond,
		Error:            "",
		Diff: compare.Diff{Differences: []compare.Difference{{
			Kind: compare.KindStatus, Change: compare.Changed, Baseline: "200", Candidate: "503", Semantic: true,
		}}},
		CreatedAt: time.Date(2026, time.December, 12, 10, 30, 0, 0, time.UTC),
	}
	if _, err := store.SaveResult(ctx, &want); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.ListResults(ctx, runID)
	if err != nil || len(got) != 1 {
		t.Fatalf("results after reopen = %d, %v", len(got), err)
	}
	if got[0].RunID != want.RunID || got[0].CaptureID != want.CaptureID || got[0].Method != want.Method || got[0].Path != want.Path || got[0].BaselineStatus != want.BaselineStatus || got[0].CandidateStatus != want.CandidateStatus || got[0].BaselineLatency != want.BaselineLatency || got[0].CandidateLatency != want.CandidateLatency || got[0].Error != want.Error || !got[0].CreatedAt.Equal(want.CreatedAt) {
		t.Fatalf("reopened result metadata mismatch: got %+v", got[0])
	}
	wantDiff, _ := json.Marshal(want.Diff)
	gotDiff, _ := json.Marshal(got[0].Diff)
	if string(gotDiff) != string(wantDiff) {
		t.Fatal("reopened result diff mismatch")
	}
}

func TestSaveResultsRollsBackOnForeignKeyFailure(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	runID, err := store.CreateRun(ctx, "replay", "http://candidate")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_second_result BEFORE INSERT ON results WHEN NEW.capture_id = 2 BEGIN SELECT RAISE(ABORT, 'rejected result'); END`); err != nil {
		t.Fatal(err)
	}

	results := []Result{
		{CaptureID: 1, Method: "GET", Path: "/valid"},
		{CaptureID: 2, Method: "GET", Path: "/rejected"},
	}
	if err := store.SaveResults(ctx, runID, results); err == nil {
		t.Fatal("SaveResults accepted an invalid batch")
	}
	got, err := store.ListResults(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("failed batch left %d partial results", len(got))
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if worker%2 == 0 {
					if _, err := store.SaveCapture(ctx, &Capture{RequestID: "concurrent", CapturedAt: time.Now(), Method: "GET", Host: "example.test", Path: "/read-write", RequestHeaders: http.Header{}, ResponseHeaders: http.Header{}}); err != nil {
						errs <- err
						return
					}
					continue
				}
				if _, err := store.ListCaptures(ctx, Filter{Path: "/read-write", Limit: 10}); err != nil {
					errs <- err
					return
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent storage operation failed: %v", err)
	}
	count, err := store.CountCaptures(ctx, Filter{Path: "/read-write"})
	if err != nil || count != workers/2*20 {
		t.Fatalf("capture count = %d, %v", count, err)
	}
}

func TestClosedStorePropagatesOperationErrors(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CountCaptures(context.Background(), Filter{}); err == nil {
		t.Fatal("CountCaptures succeeded after the database was closed")
	}
	if _, err := store.SaveCapture(context.Background(), sampleForGuarantee()); err == nil {
		t.Fatal("SaveCapture succeeded after the database was closed")
	}
}

func TestSaveCapturePropagatesInsertFailureWithoutAssigningID(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "capture-insert-failure.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.db.Exec(`CREATE TRIGGER reject_capture BEFORE INSERT ON captures BEGIN SELECT RAISE(ABORT, 'rejected capture'); END`); err != nil {
		t.Fatal(err)
	}
	capture := &Capture{RequestID: "failed", CapturedAt: time.Now(), Method: "GET", Host: "example.test", Path: "/rejected", RequestHeaders: http.Header{}, ResponseHeaders: http.Header{}}
	if _, err := store.SaveCapture(context.Background(), capture); err == nil {
		t.Fatal("SaveCapture accepted a rejected insert")
	}
	if capture.ID != 0 {
		t.Fatal("failed insertion assigned an ID")
	}
	count, err := store.CountCaptures(context.Background(), Filter{})
	if err != nil || count != 0 {
		t.Fatalf("capture count after failed insert = %d, %v", count, err)
	}
}

func sampleForGuarantee() *Capture {
	return &Capture{RequestID: "closed", CapturedAt: time.Now(), Method: "GET", Host: "example.test", Path: "/closed", RequestHeaders: http.Header{}, ResponseHeaders: http.Header{}}
}
