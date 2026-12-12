package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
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
