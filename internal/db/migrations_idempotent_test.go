package db

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestMigrationsResumeAfterPartialExecution(t *testing.T) {
	all := allMigrations()
	for idx, target := range all {
		if len(target.SQL) < 2 {
			continue
		}
		t.Run(target.Version+"_"+target.Name, func(t *testing.T) {
			d, err := Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: ":memory:"})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() {
				if cerr := d.Close(); cerr != nil {
					t.Errorf("close: %v", cerr)
				}
			}()

			if _, err := d.Exec(TranslateDDL(d.Driver, `
				CREATE TABLE IF NOT EXISTS migrations (
					version VARCHAR(20) PRIMARY KEY,
					name VARCHAR(255) NOT NULL,
					applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
				)
			`)); err != nil {
				t.Fatalf("create migrations table: %v", err)
			}

			// Apply all migrations prior to target cleanly.
			for i := 0; i < idx; i++ {
				m := all[i]
				for _, stmt := range m.SQL {
					if err := execMigrationStatement(d, stmt); err != nil {
						t.Fatalf("prior migration %s stmt failed: %v", m.Version, err)
					}
				}
				if m.Fn != nil {
					if err := m.Fn(d); err != nil {
						t.Fatalf("prior migration %s fn failed: %v", m.Version, err)
					}
				}
				if _, err := d.Exec(`INSERT INTO migrations (version, name, applied_at) VALUES (?, ?, ?)`, m.Version, m.Name, core.NowUTC()); err != nil {
					t.Fatalf("record prior migration %s: %v", m.Version, err)
				}
			}

			// Simulate a crash right after executing only the first SQL statement of target.
			for _, stmt := range target.SQL {
				if strings.TrimSpace(stmt) == "" {
					continue
				}
				if err := execMigrationStatement(d, stmt); err != nil {
					t.Fatalf("partial first stmt of %s failed: %v", target.Version, err)
				}
				break
			}

			// Resuming Migrate() must succeed and finish all remaining migrations.
			if _, err := d.Migrate(); err != nil {
				t.Fatalf("resume Migrate() after partial %s failed: %v", target.Version, err)
			}
		})
	}
}

func TestMigrationsConcurrentStartupSafe(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	const workers = 4
	var wg sync.WaitGroup
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d, err := Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: dbPath})
			if err != nil {
				errs[idx] = err
				return
			}
			defer func() {
				if cerr := d.Close(); cerr != nil && errs[idx] == nil {
					errs[idx] = cerr
				}
			}()
			<-start
			_, errs[idx] = d.MigrateWithLock()
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d migrate failed: %v", i, err)
		}
	}
}

func TestDataMigrationFunctionsReturnErrorsOnQueryFailure(t *testing.T) {
	d, err := Open(&core.Config{DBDriver: "sqlite", DBSQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() {
		if cerr := d.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	}()
	// Tables do not exist, so data migrations must report errors instead of succeeding silently.
	if err := migrateLegacyAfterPostSlot(d); err == nil {
		t.Fatalf("expected migrateLegacyAfterPostSlot to return error when slot_placements is missing")
	}
	if err := decodeTermSlugs(d); err == nil {
		t.Fatalf("expected decodeTermSlugs to return error when categories/tags are missing")
	}
}
