package cli

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/s3client"
	"github.com/typedock/typedock/internal/theme"
)

const (
	StatusOK    = "ok"
	StatusWarn  = "warn"
	StatusError = "error"
)

// CheckItem is one machine-readable diagnostic result emitted by doctor/check/validate.
type CheckItem struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message"`
	FixHint string `json:"fix_hint,omitempty"`
}

// CheckSummary aggregates counts by severity.
type CheckSummary struct {
	OK    int `json:"ok"`
	Warn  int `json:"warn"`
	Error int `json:"error"`
}

// CheckReport is the top-level structured output for doctor, check, and validate commands.
type CheckReport struct {
	Command string       `json:"command"`
	Status  string       `json:"status"`
	Summary CheckSummary `json:"summary"`
	Items   []CheckItem  `json:"items"`
}

func newCheckReport(command string) *CheckReport {
	return &CheckReport{
		Command: command,
		Status:  StatusOK,
		Items:   []CheckItem{},
	}
}

func (r *CheckReport) add(item CheckItem) {
	r.Items = append(r.Items, item)
	switch item.Status {
	case StatusOK:
		r.Summary.OK++
	case StatusWarn:
		r.Summary.Warn++
		if r.Status == StatusOK {
			r.Status = StatusWarn
		}
	case StatusError:
		r.Summary.Error++
		r.Status = StatusError
	}
}

func (r *CheckReport) emitAndExit(w io.Writer, jsonOut bool) error {
	if jsonOut {
		if err := WriteJSON(w, r); err != nil {
			return &ExitError{Code: 1, Err: err}
		}
	} else {
		for _, it := range r.Items {
			line := fmt.Sprintf("[%-5s] %s: %s", strings.ToUpper(it.Status), it.ID, it.Message)
			if it.FixHint != "" {
				line += " (hint: " + it.FixHint + ")"
			}
			if _, err := fmt.Fprintln(w, line); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
		}
		if _, err := fmt.Fprintf(w, "Summary (%s): status=%s ok=%d warn=%d error=%d\n",
			r.Command, r.Status, r.Summary.OK, r.Summary.Warn, r.Summary.Error); err != nil {
			return &ExitError{Code: 1, Err: err}
		}
	}
	switch r.Status {
	case StatusError:
		return &ExitError{Code: 1}
	case StatusWarn:
		return &ExitError{Code: 2}
	default:
		return nil
	}
}

// RunDoctor executes `-cli doctor [-json]`.
// Exit codes: 0 = all ok, 2 = warnings present, 1 = errors present.
// Security note: doctor output includes local filesystem paths and deployment diagnostics;
// treat it as operator-only output and avoid pasting it verbatim into public CI logs.
func RunDoctor(args []string, cfg *core.Config, database *db.DB, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	rep := newCheckReport("doctor")

	// 1. Database connectivity
	if database == nil {
		rep.add(CheckItem{
			ID:      "db.connection",
			Status:  StatusError,
			Message: "Database connection is not initialized",
			FixHint: "Verify database configuration in config.json or environment variables.",
		})
	} else if err := database.Ping(); err != nil {
		rep.add(CheckItem{
			ID:      "db.connection",
			Status:  StatusError,
			Message: fmt.Sprintf("Database ping failed: %v", err),
			FixHint: "Check database file permissions or connection credentials.",
		})
	} else {
		rep.add(CheckItem{
			ID:      "db.connection",
			Status:  StatusOK,
			Message: fmt.Sprintf("Database reachable (driver=%s)", cfg.DBDriver),
		})
	}

	// 2. Migrations table & applied count
	if database != nil {
		if st, err := database.MigrationStatus(); err != nil {
			rep.add(CheckItem{
				ID:      "db.migrations",
				Status:  StatusWarn,
				Message: fmt.Sprintf("Migrations table not initialized or unreadable: %v", err),
				FixHint: "Run `./typedock -cli migrate` to initialize and apply pending migrations.",
			})
		} else if !st.TableExists || st.AppliedCount == 0 {
			rep.add(CheckItem{
				ID:      "db.migrations",
				Status:  StatusWarn,
				Message: "No migrations applied yet",
				FixHint: "Run `./typedock -cli migrate`.",
			})
		} else if st.PendingCount > 0 {
			rep.add(CheckItem{
				ID:      "db.migrations",
				Status:  StatusWarn,
				Message: fmt.Sprintf("%d migrations recorded, %d pending", st.AppliedCount, st.PendingCount),
				FixHint: "Run `./typedock -cli migrate` before starting new web revisions.",
			})
		} else {
			rep.add(CheckItem{
				ID:      "db.migrations",
				Status:  StatusOK,
				Message: fmt.Sprintf("%d migrations recorded (up to date)", st.AppliedCount),
			})
		}
	}

	// 3. Writable runtime directories (distinguish container modes with WorkDir vs standard mode)
	var doctorPkgStore *pkgstore.Store
	if cfg != nil && cfg.UsesSeparateWorkDir() {
		if cfg.IsManaged() {
			checkWritableDir(rep, "storage.data_dir", cfg.DataDir)
		}
		checkWritableDir(rep, "storage.work_dir", cfg.EffectiveWorkDir())
		if valErr := cfg.ValidateRuntime(core.RuntimeValidateWeb); valErr != nil {
			rep.add(CheckItem{
				ID:      "runtime.config",
				Status:  StatusError,
				Message: valErr.Error(),
				FixHint: fmt.Sprintf("Set required %s environment variables (TYPEDOCK_MODE, DB_DRIVER, APP_KEY, SESSION_SECRET, TYPEDOCK_MEDIA_URI, S3_AUTH).", cfg.EffectiveMode()),
			})
		} else {
			rep.add(CheckItem{
				ID:      "runtime.config",
				Status:  StatusOK,
				Message: fmt.Sprintf("Runtime configuration valid (TYPEDOCK_MODE=%s)", cfg.EffectiveMode()),
			})
			if client, drvName, err := s3client.NewFromCoreConfig(cfg); err != nil {
				rep.add(CheckItem{
					ID:      "storage.object_storage",
					Status:  StatusError,
					Message: fmt.Sprintf("Object storage configuration error: %v", err),
				})
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				connErr := client.TestConnectionContext(ctx)
				cancel()
				if connErr != nil {
					rep.add(CheckItem{
						ID:      "storage.object_storage",
						Status:  StatusError,
						Message: fmt.Sprintf("Object storage (%s) check failed: %v", drvName, connErr),
						FixHint: "Verify IAM role permissions, bucket name, and network connectivity.",
					})
				} else {
					rep.add(CheckItem{
						ID:      "storage.object_storage",
						Status:  StatusOK,
						Message: fmt.Sprintf("Object storage reachable (driver=%s, auth=%s)", drvName, client.Cfg.AuthMode),
					})
				}
				if database != nil {
					doctorPkgStore = pkgstore.NewStore(database, media.NewS3KeyedStorage(client, drvName), cfg.EffectiveWorkDir())
				}
			}
		}
		if strings.TrimSpace(os.Getenv("TYPEDOCK_ADMIN_PASSWORD")) != "" {
			rep.add(CheckItem{
				ID:      "security.init_password",
				Status:  StatusWarn,
				Message: "TYPEDOCK_ADMIN_PASSWORD is set in environment",
				FixHint: "Supply TYPEDOCK_ADMIN_PASSWORD only for initial bootstrap / `-cli seed` and remove it from steady-state web service configuration.",
			})
		}
	} else {
		checkWritableDir(rep, "storage.data_dir", cfg.DataDir)
		checkWritableDir(rep, "storage.uploads_dir", cfg.UploadsDir())
	}

	// 4. Secret strength checks
	if len(strings.TrimSpace(cfg.AppKey)) < 32 || len(strings.TrimSpace(cfg.SessionSecret)) < 32 {
		rep.add(CheckItem{
			ID:      "security.secrets",
			Status:  StatusWarn,
			Message: "APP_KEY or SESSION_SECRET is shorter than 32 characters",
			FixHint: "Set strong random APP_KEY and SESSION_SECRET values (at least 32 chars) in config or environment.",
		})
	} else {
		rep.add(CheckItem{
			ID:      "security.secrets",
			Status:  StatusOK,
			Message: "APP_KEY and SESSION_SECRET are configured",
		})
	}

	// 5. Queue health (pending & failed jobs)
	if database != nil {
		var pending, failed int
		pErr := database.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'pending'`).Scan(&pending)
		fErr := database.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'failed'`).Scan(&failed)
		if pErr != nil || fErr != nil {
			rep.add(CheckItem{
				ID:      "queue.jobs",
				Status:  StatusWarn,
				Message: "Could not inspect jobs table (migrations may be pending)",
				FixHint: "Run `./typedock -cli migrate`.",
			})
		} else if failed > 0 {
			rep.add(CheckItem{
				ID:      "queue.jobs",
				Status:  StatusWarn,
				Message: fmt.Sprintf("Queue has %d failed job(s) and %d pending job(s)", failed, pending),
				FixHint: "Inspect `jobs.last_error` and run `./typedock -cli queue-work`.",
			})
		} else {
			rep.add(CheckItem{
				ID:      "queue.jobs",
				Status:  StatusOK,
				Message: fmt.Sprintf("Queue healthy (pending=%d, failed=0)", pending),
			})
		}
	}

	// 6. API key expiration checks
	if database != nil && authSvc != nil {
		checkAPIKeyExpiries(rep, database, time.Now().UTC())
	}

	// 7. Active theme health
	if database != nil && cfg != nil && cfg.ThemesDir != "" {
		siteSvc := content.NewSiteService(database)
		slotSvc := component.NewSlotService(database)
		loader := theme.NewLoader(cfg.ThemesDir, siteSvc, slotSvc)
		if doctorPkgStore != nil {
			loader.PkgStore = doctorPkgStore
			loader.MediaBaseURL = cfg.MediaBaseURL
		}
		activeSlug := siteSvc.Info().ActiveTheme
		if m, err := loader.Load(activeSlug); err != nil {
			rep.add(CheckItem{
				ID:      "themes.active",
				Status:  StatusError,
				Message: fmt.Sprintf("Active theme %q failed to load: %v", activeSlug, err),
				FixHint: "Verify themes/<slug>/theme.json exists or switch to an installed theme.",
			})
		} else {
			rep.add(CheckItem{
				ID:      "themes.active",
				Status:  StatusOK,
				Message: fmt.Sprintf("Active theme %q (v%s) loaded cleanly", m.Slug, m.Version),
			})
		}
	}

	return rep.emitAndExit(stdout, *jsonOut)
}

func checkWritableDir(rep *CheckReport, id, dir string) {
	if strings.TrimSpace(dir) == "" {
		rep.add(CheckItem{
			ID:      id,
			Status:  StatusError,
			Message: "Directory path is empty",
		})
		return
	}
	info, err := os.Stat(dir)
	if err != nil {
		rep.add(CheckItem{
			ID:      id,
			Status:  StatusError,
			Message: fmt.Sprintf("Directory %q is missing or inaccessible: %v", dir, err),
			FixHint: "Create the directory and grant write permissions to the TypeDock process.",
		})
		return
	}
	if !info.IsDir() {
		rep.add(CheckItem{
			ID:      id,
			Status:  StatusError,
			Message: fmt.Sprintf("%q is not a directory", dir),
		})
		return
	}
	probe, err := os.CreateTemp(dir, ".typedock-doctor-*")
	if err != nil {
		rep.add(CheckItem{
			ID:      id,
			Status:  StatusError,
			Message: fmt.Sprintf("Directory %q is not writable: %v", dir, err),
			FixHint: fmt.Sprintf("Adjust filesystem permissions on %q.", dir),
		})
		return
	}
	probeName := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(probeName)
	if closeErr != nil || removeErr != nil {
		rep.add(CheckItem{
			ID:      id,
			Status:  StatusWarn,
			Message: fmt.Sprintf("Directory %q write probe cleanup failed", filepath.Clean(dir)),
		})
		return
	}
	rep.add(CheckItem{
		ID:      id,
		Status:  StatusOK,
		Message: fmt.Sprintf("Directory %q is writable", filepath.Clean(dir)),
	})
}

func checkAPIKeyExpiries(rep *CheckReport, database *db.DB, now time.Time) {
	rows, err := database.Query(`SELECT id, name, key_prefix, expires_at FROM api_keys`)
	if err != nil {
		rep.add(CheckItem{
			ID:      "apikeys.expiry",
			Status:  StatusWarn,
			Message: fmt.Sprintf("Could not inspect api_keys: %v", err),
		})
		return
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			rep.add(CheckItem{
				ID:      "apikeys.expiry",
				Status:  StatusWarn,
				Message: fmt.Sprintf("Error closing api_keys cursor: %v", closeErr),
			})
		}
	}()

	totalActive := 0
	expired := 0
	expiringSoon := 0
	soonThreshold := now.Add(14 * 24 * time.Hour)

	for rows.Next() {
		var id, name, prefix string
		var expiresAt sql.NullString
		if err := rows.Scan(&id, &name, &prefix, &expiresAt); err != nil {
			continue
		}
		totalActive++
		if !expiresAt.Valid || strings.TrimSpace(expiresAt.String) == "" {
			continue
		}
		exp, err := parseTimestamp(expiresAt.String)
		if err != nil {
			continue
		}
		if exp.Before(now) {
			expired++
			rep.add(CheckItem{
				ID:      "apikeys.expired." + id,
				Status:  StatusWarn,
				Message: fmt.Sprintf("API key %q (%s) expired at %s", name, prefix, expiresAt.String),
				FixHint: fmt.Sprintf("Rotate or revoke key with `./typedock -cli apikey revoke -id %s`.", id),
			})
		} else if exp.Before(soonThreshold) {
			expiringSoon++
			rep.add(CheckItem{
				ID:      "apikeys.expiring_soon." + id,
				Status:  StatusWarn,
				Message: fmt.Sprintf("API key %q (%s) expires soon (%s)", name, prefix, expiresAt.String),
				FixHint: "Create a replacement key before expiry and update dependent agents.",
			})
		}
	}
	if err := rows.Err(); err != nil {
		rep.add(CheckItem{
			ID:      "apikeys.expiry",
			Status:  StatusWarn,
			Message: fmt.Sprintf("Error iterating api_keys: %v", err),
		})
		return
	}
	if expired == 0 && expiringSoon == 0 {
		rep.add(CheckItem{
			ID:      "apikeys.expiry",
			Status:  StatusOK,
			Message: fmt.Sprintf("%d active API key(s), none expired or expiring within 14 days", totalActive),
		})
	}
}

func parseTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", raw)
}
