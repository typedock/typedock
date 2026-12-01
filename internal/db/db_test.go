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
	if len(res.Applied) != 22 {
		// TypeDock migrations skip number 09 (1..8, 10..23 = 22 migrations)
		t.Fatalf("applied migrations = %d, want 22: %v", len(res.Applied), res.Applied)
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

	// Seed must place author_profile in after_content (not legacy after_post)
	var afterPostCount, afterContentAuthorCount int
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_post'`).Scan(&afterPostCount)
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_content' AND component_type = 'author_profile'`).Scan(&afterContentAuthorCount)
	if afterPostCount != 0 || afterContentAuthorCount != 1 {
		t.Fatalf("seeded slots mismatch: after_post=%d after_content_author=%d", afterPostCount, afterContentAuthorCount)
	}

	// Simulate legacy DB with duplicate after_post + custom component and verify migration deduplicates safely
	now := core.NowUTC()
	_, _ = d.Exec(`INSERT INTO slot_placements (id, slot_name, component_type, params, sort_order, created_at) VALUES (?, 'after_post', 'author_profile', '{}', 0, ?)`, core.NewID(), now)
	_, _ = d.Exec(`INSERT INTO slot_placements (id, slot_name, component_type, params, sort_order, created_at) VALUES (?, 'after_post', 'custom_banner', '{}', 5, ?)`, core.NewID(), now)
	if err := migrateLegacyAfterPostSlot(d); err != nil {
		t.Fatalf("migrateLegacyAfterPostSlot: %v", err)
	}
	var customMoved int
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_post'`).Scan(&afterPostCount)
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_content' AND component_type = 'author_profile'`).Scan(&afterContentAuthorCount)
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements WHERE slot_name = 'after_content' AND component_type = 'custom_banner'`).Scan(&customMoved)
	if afterPostCount != 0 || afterContentAuthorCount != 1 || customMoved != 1 {
		t.Fatalf("legacy migration result mismatch: after_post=%d author=%d custom=%d", afterPostCount, afterContentAuthorCount, customMoved)
	}
}
