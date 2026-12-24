package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

func TestInstallClosedAcrossWorkersAfterCustomStorageInstall(t *testing.T) {
	rootDir := t.TempDir()
	defaultDataDir := filepath.Join(rootDir, "storage")
	customDataDir := filepath.Join(t.TempDir(), "external-storage")

	makeWorker := func() *Handler {
		cfg, err := core.LoadConfig(rootDir, defaultDataDir)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if err := cfg.EnsureDirs(); err != nil {
			t.Fatalf("EnsureDirs: %v", err)
		}
		database, err := db.Open(cfg)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() {
			if cerr := database.Close(); cerr != nil {
				t.Errorf("close db: %v", cerr)
			}
		})
		if _, err := database.Migrate(); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		h, err := NewHandler(Handler{Config: cfg, DB: database})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		return h
	}

	workerA := makeWorker()
	workerB := makeWorker()

	// Worker A installs into a custom external storage directory.
	form := url.Values{
		"site_name":         {"Legit Site"},
		"site_language":     {"en"},
		"admin_name":        {"Admin"},
		"admin_email":       {"admin@example.com"},
		"admin_password":    {"StrongPass123!"},
		"storage_mode":      {"external"},
		"external_data_dir": {customDataDir},
		"db_driver":         {"sqlite"},
	}
	reqA := httptest.NewRequest(http.MethodPost, "/admin/install", strings.NewReader(form.Encode()))
	reqA.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recA := httptest.NewRecorder()
	workerA.handleInstallPost(recA, reqA)
	if recA.Code != http.StatusFound {
		t.Fatalf("workerA install status = %d, want 302; body=%s", recA.Code, recA.Body.String())
	}

	// Worker B (still pointing at the old empty DB) must immediately see the site as installed
	// for both GET and POST /admin/install.
	getReqB := httptest.NewRequest(http.MethodGet, "/admin/install", nil)
	getRecB := httptest.NewRecorder()
	workerB.handleInstallGet(getRecB, getReqB)
	if getRecB.Code != http.StatusFound || !strings.HasSuffix(getRecB.Header().Get("Location"), "/admin/login") {
		t.Fatalf("workerB GET /admin/install was not closed: status=%d loc=%q", getRecB.Code, getRecB.Header().Get("Location"))
	}

	postReqB := httptest.NewRequest(http.MethodPost, "/admin/install", strings.NewReader(form.Encode()))
	postReqB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRecB := httptest.NewRecorder()
	workerB.handleInstallPost(postRecB, postReqB)
	if postRecB.Code != http.StatusFound || !strings.HasSuffix(postRecB.Header().Get("Location"), "/admin/login") {
		t.Fatalf("workerB POST /admin/install was not closed: status=%d loc=%q", postRecB.Code, postRecB.Header().Get("Location"))
	}
}
