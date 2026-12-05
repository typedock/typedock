package db

import (
	"path/filepath"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestPerformanceIndexesAndSQLiteTuning(t *testing.T) {
	tmp := t.TempDir()
	cfg := core.DefaultConfig(tmp)
	cfg.DBSQLitePath = filepath.Join(tmp, "perf.db")

	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	if _, err := d.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	wantIndexes := []string{
		"ix_post_categories_category_post",
		"ix_post_tags_tag_post",
		"ix_posts_type_slug",
		"ix_posts_author_type_status",
		"ix_posts_parent",
		"ix_posts_status_scheduled",
		"ix_post_revisions_post_created",
		"ix_sessions_expires",
		"ix_sessions_user",
		"ix_media_uploaded_created",
	}
	for _, idx := range wantIndexes {
		var name string
		err := d.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name)
		if err != nil || name != idx {
			t.Errorf("expected performance index %q to exist (err=%v)", idx, err)
		}
	}

	var cacheSize int
	if err := d.QueryRow(`PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		t.Fatalf("PRAGMA cache_size: %v", err)
	}
	if cacheSize != -16000 {
		t.Errorf("PRAGMA cache_size = %d, want -16000", cacheSize)
	}

	var tempStore int
	if err := d.QueryRow(`PRAGMA temp_store`).Scan(&tempStore); err != nil {
		t.Fatalf("PRAGMA temp_store: %v", err)
	}
	if tempStore != 2 {
		t.Errorf("PRAGMA temp_store = %d, want 2 (MEMORY)", tempStore)
	}
}
