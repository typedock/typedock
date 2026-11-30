package db

import (
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestOpenAndMigrate(t *testing.T) {
	cfg := core.DefaultConfig(t.TempDir())
	cfg.DBSQLitePath = ":memory:"

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer d.Close()

	res, err := d.Migrate()
	if err != nil {
		t.Fatalf("Migrate() error: %v", err)
	}
	if len(res.Applied) != 20 {
		// TypeDock migrations skip number 09 (1..8, 10..21 = 20 migrations)
		t.Fatalf("applied migrations = %d, want 20: %v", len(res.Applied), res.Applied)
	}

	// Re-running Migrate must be a no-op
	res2, err := d.Migrate()
	if err != nil {
		t.Fatalf("second Migrate() error: %v", err)
	}
	if len(res2.Applied) != 0 {
		t.Fatalf("second Migrate() applied %d, want 0", len(res2.Applied))
	}

	// Verify seed works cleanly
	hasUsers, err := d.HasUsers()
	if err != nil || hasUsers {
		t.Fatalf("HasUsers() = %v, %v; want false, nil", hasUsers, err)
	}

	adminID, err := d.SeedInitial(SeedOptions{
		SiteName:      "Test Site",
		AdminEmail:    "admin@example.com",
		AdminName:     "Admin",
		AdminPassword: "password123456",
		WithDemo:      true,
	})
	if err != nil {
		t.Fatalf("SeedInitial() error: %v", err)
	}
	if adminID == "" {
		t.Fatal("expected non-empty adminID")
	}

	hasUsers, err = d.HasUsers()
	if err != nil || !hasUsers {
		t.Fatalf("HasUsers() after seed = %v, %v; want true, nil", hasUsers, err)
	}
}
