package db

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestSnapshotSQLiteCapturesWALAndUses0600(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "live.db")
	dstPath := filepath.Join(dir, "backups", "snap.db")

	cfg := &core.Config{DBDriver: "sqlite", DBSQLitePath: srcPath}
	liveDB, err := Open(cfg)
	if err != nil {
		t.Fatalf("open live db: %v", err)
	}
	defer func() {
		if cerr := liveDB.Close(); cerr != nil {
			t.Errorf("close live db: %v", cerr)
		}
	}()

	if _, err := liveDB.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	for i := 1; i <= 50; i++ {
		if _, err := liveDB.Exec(`INSERT INTO notes (id, body) VALUES (?, ?)`, i, "row"); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	// Take snapshot while liveDB is still open (WAL may not be checkpointed).
	if err := SnapshotSQLitePath(srcPath, dstPath); err != nil {
		t.Fatalf("SnapshotSQLitePath: %v", err)
	}

	fi, err := os.Stat(dstPath)
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Fatalf("snapshot mode = %o, want 0600", mode)
	}

	snapDB, err := Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: dstPath})
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer func() {
		if cerr := snapDB.Close(); cerr != nil {
			t.Errorf("close snapshot: %v", cerr)
		}
	}()

	var count int
	if err := snapDB.QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&count); err != nil {
		t.Fatalf("query snapshot: %v", err)
	}
	if count != 50 {
		t.Fatalf("snapshot row count = %d, want 50", count)
	}
}
