package storage

import (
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
