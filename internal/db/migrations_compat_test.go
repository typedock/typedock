package db

import (
	"errors"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestCheckSchemaCompatibilityRejectsUnknownMigrationsAndNewerMinVersion(t *testing.T) {
	d, err := Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		if cerr := d.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}()
	if _, err := d.Migrate(); err != nil {
		t.Fatalf("initial Migrate: %v", err)
	}

	// 1. Insert a future unknown migration version -> MigrationStatus must not report UpToDate and Migrate must fail.
	if _, err := d.Exec(`INSERT INTO migrations (version, name, applied_at) VALUES ('20990101000001', 'FutureMigration', '2099-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert future migration: %v", err)
	}
	st, err := d.MigrationStatus()
	if err != nil {
		t.Fatalf("MigrationStatus: %v", err)
	}
	if st.UpToDate {
		t.Fatalf("expected UpToDate=false when unknown future migration exists")
	}
	if len(st.UnknownMigrations) != 1 || st.UnknownMigrations[0] != "20990101000001" {
		t.Fatalf("UnknownMigrations = %v, want [20990101000001]", st.UnknownMigrations)
	}
	if _, err := d.Migrate(); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("Migrate error = %v, want ErrIncompatibleSchema", err)
	}

	// Remove future migration and test min_compatible_version guard against an older binary version.
	if _, err := d.Exec(`DELETE FROM migrations WHERE version = '20990101000001'`); err != nil {
		t.Fatalf("delete future migration: %v", err)
	}
	origVer := core.Version
	t.Cleanup(func() { core.Version = origVer })
	core.Version = "0.8.0"
	if err := d.CheckSchemaCompatibility(); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("CheckSchemaCompatibility for v0.8.0 against min %s = %v, want ErrIncompatibleSchema", core.MinCompatibleDBVersion, err)
	}
	stOlder, err := d.MigrationStatus()
	if err != nil {
		t.Fatalf("MigrationStatus for v0.8.0: %v", err)
	}
	if stOlder.UpToDate {
		t.Fatalf("expected MigrationStatus.UpToDate=false when core.Version=0.8.0 < min_compatible_version")
	}
	core.Version = "0.8.1"
	if err := d.CheckSchemaCompatibility(); err != nil {
		t.Fatalf("CheckSchemaCompatibility for v0.8.1 = %v, want nil", err)
	}

	// Unused snapshots table must be dropped by migration 20240001000039.
	if exists, err := legacyTableExists(d, "snapshots"); err != nil || exists {
		t.Fatalf("snapshots table should not exist after migration: exists=%v err=%v", exists, err)
	}
}
