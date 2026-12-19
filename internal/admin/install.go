package admin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/theme"
)

var installSubmitMu sync.Mutex

type envCheck struct {
	Label  string
	Value  string
	Status string // "ok" | "warn" | "error"
}

// checkAlreadyInstalled checks if users already exist, failing CLOSED on DB errors
// so transient DB outages (e.g. SQLITE_BUSY or network DB timeout) can NEVER reopen /admin/install.
func (h *Handler) checkAlreadyInstalled() (installed bool, dbErr error) {
	has, err := h.DB.HasUsers()
	if err != nil {
		return true, err
	}
	return has, nil
}

func isForbiddenExternalDataDir(p string) bool {
	cleaned := filepath.Clean(p)
	if cleaned == "/" || cleaned == "." || strings.ContainsRune(p, '\x00') {
		return true
	}
	sl := strings.ToLower(filepath.ToSlash(cleaned))
	for _, sys := range []string{"/etc", "/bin", "/sbin", "/usr", "/proc", "/sys", "/dev", "/boot", "/root", "/lib", "/lib64"} {
		if sl == sys || strings.HasPrefix(sl, sys+"/") {
			return true
		}
	}
	return false
}

func (h *Handler) buildInstallViewData(r *http.Request, overrides map[string]any) map[string]any {
	suggestedExt, extWritable := core.SuggestExternalDataDir(h.Config.RootDir)
	localDataDir := h.Config.DataDir
	localWritable := core.CheckDirWritable(localDataDir)
	uploadsWritable := core.CheckDirWritable(h.Config.UploadsDir())
	rootWritable := core.CheckDirWritable(h.Config.RootDir)
	underPublic := core.IsUnderPublicHTML(localDataDir)

	runtimeMode := "Standalone HTTP"
	if core.IsFastCGI() {
		runtimeMode = "FastCGI (mod_fcgid)"
	} else if core.IsCGI() {
		runtimeMode = "CGI"
	}
	httpsStatus := "warn"
	httpsVal := "HTTP (local / behind proxy)"
	if core.IsHTTPS(r) {
		httpsStatus = "ok"
		httpsVal = "HTTPS (Secure cookies active)"
	}
	bp := core.BasePath(r.Context())
	if bp == "" {
		bp = "/ (domain root)"
	}

	checks := []envCheck{
		{Label: "Runtime", Value: runtimeMode, Status: "ok"},
		{Label: "Base Path", Value: bp, Status: "ok"},
		{Label: "Transport", Value: httpsVal, Status: httpsStatus},
		{
			Label:  "Storage Dir",
			Value:  localDataDir,
			Status: boolStatus(localWritable),
		},
		{
			Label:  "Uploads Dir",
			Value:  h.Config.UploadsDir(),
			Status: boolStatus(uploadsWritable),
		},
		{
			Label:  "config.json",
			Value:  filepath.Join(h.Config.RootDir, "config.json"),
			Status: boolStatus(rootWritable),
		},
	}

	themes, _ := h.ThemeLoader.List()

	data := map[string]any{
		"hide_sidebar":       true,
		"checks":             checks,
		"themes":             themes,
		"local_data_dir":     localDataDir,
		"local_under_public": underPublic,
		"suggested_ext_dir":  suggestedExt,
		"ext_dir_writable":   extWritable,
		"root_writable":      rootWritable,
		"storage_mode":       "local",
		"external_data_dir":  suggestedExt,
		"db_driver":          h.Config.DBDriver,
		"db_host":            h.Config.DBHost,
		"db_port":            h.Config.DBPort,
		"db_database":        h.Config.DBDatabase,
		"db_username":        h.Config.DBUsername,
		"db_url":             h.Config.DBURL,
		"site_name":          "My TypeDock Site",
		"site_description":   "Fast, declarative CMS powered by Go",
		"selected_theme":     "kinari",
		"admin_name":         "Admin",
		"admin_email":        "",
		"with_demo":          true,
	}
	for k, v := range overrides {
		data[k] = v
	}
	return data
}

func boolStatus(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}

func (h *Handler) handleInstallGet(w http.ResponseWriter, r *http.Request) {
	installed, dbErr := h.checkAlreadyInstalled()
	if dbErr != nil {
		slog.Error("install check failed (database unavailable)", "err", dbErr)
		http.Error(w, "Database temporarily unavailable. Please try again later.", http.StatusServiceUnavailable)
		return
	}
	if installed {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}
	h.render(w, r, "install.html", "", h.buildInstallViewData(r, nil))
}

// buildTargetConfigFromInstallForm constructs a cloned *core.Config from installer inputs
// and reports whether storage or database settings differ from the current runtime config.
func (h *Handler) buildTargetConfigFromInstallForm(r *http.Request) (newCfg *core.Config, needsReconfig bool, err error) {
	cp := *h.Config
	newCfg = &cp

	storageMode := strings.TrimSpace(r.FormValue("storage_mode"))
	if storageMode == "" {
		storageMode = "local"
	}

	if storageMode == "external" {
		extDir := strings.TrimSpace(r.FormValue("external_data_dir"))
		if extDir == "" {
			return nil, false, fmt.Errorf("external storage directory path is required")
		}
		if !filepath.IsAbs(extDir) {
			extDir = filepath.Clean(filepath.Join(h.Config.RootDir, extDir))
		} else {
			extDir = filepath.Clean(extDir)
		}
		if isForbiddenExternalDataDir(extDir) {
			return nil, false, fmt.Errorf("storage directory path is not permitted")
		}
		if !core.CheckDirWritable(extDir) {
			return nil, false, fmt.Errorf("storage directory is not writable")
		}
		if filepath.Clean(extDir) != filepath.Clean(h.Config.DataDir) {
			newCfg.DataDir = extDir
			newCfg.DBSQLitePath = filepath.Join(extDir, "cms.db")
			needsReconfig = true
		}
	}

	driver := strings.ToLower(strings.TrimSpace(r.FormValue("db_driver")))
	if driver == "" {
		driver = h.Config.DBDriver
	}
	if driver == "" {
		driver = "sqlite"
	}

	switch driver {
	case "sqlite", "sqlite3":
		newCfg.DBDriver = "sqlite"
		if needsReconfig {
			newCfg.DBSQLitePath = filepath.Join(newCfg.DataDir, "cms.db")
		}
	case "mysql", "postgres", "pgsql", "postgresql":
		if driver == "pgsql" || driver == "postgresql" {
			driver = "postgres"
		}
		newCfg.DBDriver = driver
		newCfg.DBURL = strings.TrimSpace(r.FormValue("db_url"))
		newCfg.DBHost = strings.TrimSpace(r.FormValue("db_host"))
		if newCfg.DBHost == "" {
			newCfg.DBHost = "127.0.0.1"
		}
		if portStr := strings.TrimSpace(r.FormValue("db_port")); portStr != "" {
			if p, pErr := strconv.Atoi(portStr); pErr == nil && p > 0 {
				newCfg.DBPort = p
			}
		} else if driver == "postgres" {
			newCfg.DBPort = 5432
		} else {
			newCfg.DBPort = 3306
		}
		newCfg.DBDatabase = strings.TrimSpace(r.FormValue("db_database"))
		newCfg.DBUsername = strings.TrimSpace(r.FormValue("db_username"))
		newCfg.DBPassword = r.FormValue("db_password")
		if newCfg.DBURL == "" && newCfg.DBDatabase == "" {
			return nil, false, fmt.Errorf("%s requires a database name or connection URL", driver)
		}
		needsReconfig = true
	case "libsql", "turso":
		newCfg.DBDriver = "libsql"
		newCfg.DBURL = strings.TrimSpace(r.FormValue("db_url"))
		newCfg.DBAuthToken = strings.TrimSpace(r.FormValue("db_auth_token"))
		if newCfg.DBURL == "" {
			return nil, false, fmt.Errorf("libSQL / Turso requires DB URL (e.g. libsql://...)")
		}
		needsReconfig = true
	default:
		return nil, false, fmt.Errorf("unsupported database driver %q", driver)
	}

	if newCfg.DBDriver != h.Config.DBDriver {
		needsReconfig = true
	}

	return newCfg, needsReconfig, nil
}

// handleInstallTestDB verifies storage writability and database connectivity during setup.
func (h *Handler) handleInstallTestDB(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	installed, dbErr := h.checkAlreadyInstalled()
	if dbErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "database temporarily unavailable"})
		return
	}
	if installed {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "already installed"})
		return
	}

	newCfg, _, err := h.buildTargetConfigFromInstallForm(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
		return
	}

	if !core.CheckDirWritable(newCfg.DataDir) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":    false,
			"error": "Storage directory is not writable",
		})
		return
	}

	// For SQLite, avoid creating an empty DB file during dry-run test unless it's the active path;
	// for external SQLite path we already confirmed writability, and for network DBs we open & ping.
	if newCfg.DBDriver != "sqlite" {
		testDB, err := db.Open(newCfg)
		if err != nil {
			slog.Error("install test-db connection failed", "driver", newCfg.DBDriver, "err", err)
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": core.PublicError(h.Config, "database connection failed", err)})
			return
		}
		_ = testDB.Close()
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                true,
		"driver":            newCfg.DBDriver,
		"resolved_data_dir": newCfg.DataDir,
		"outside_webroot":   !core.IsUnderPublicHTML(newCfg.DataDir),
		"message":           fmt.Sprintf("Connection & storage check passed (%s, storage=%s)", newCfg.DBDriver, newCfg.DataDir),
	})
}

func (h *Handler) handleInstallPost(w http.ResponseWriter, r *http.Request) {
	installSubmitMu.Lock()
	defer installSubmitMu.Unlock()

	installed, dbErr := h.checkAlreadyInstalled()
	if dbErr != nil {
		slog.Error("install post check failed (database unavailable)", "err", dbErr)
		http.Error(w, "Database temporarily unavailable. Please try again later.", http.StatusServiceUnavailable)
		return
	}
	if installed {
		http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
		return
	}

	siteName := strings.TrimSpace(r.FormValue("site_name"))
	siteDesc := strings.TrimSpace(r.FormValue("site_description"))
	siteLanguage := strings.TrimSpace(r.PostFormValue("site_language"))
	if siteLanguage == "" {
		siteLanguage = "en"
	}
	themeSlug := strings.TrimSpace(r.FormValue("theme"))
	adminName := strings.TrimSpace(r.FormValue("admin_name"))
	adminEmail := strings.TrimSpace(r.FormValue("admin_email"))
	adminPass := r.FormValue("admin_password")
	adminPassConfirm := r.FormValue("admin_password_confirm")
	withDemo := r.FormValue("with_demo") == "1"

	formOverrides := map[string]any{
		"site_name":         siteName,
		"site_description":  siteDesc,
		"site_language":     siteLanguage,
		"selected_theme":    themeSlug,
		"admin_name":        adminName,
		"admin_email":       adminEmail,
		"with_demo":         withDemo,
		"storage_mode":      r.FormValue("storage_mode"),
		"external_data_dir": r.FormValue("external_data_dir"),
		"db_driver":         r.FormValue("db_driver"),
		"db_host":           r.FormValue("db_host"),
		"db_port":           r.FormValue("db_port"),
		"db_database":       r.FormValue("db_database"),
		"db_username":       r.FormValue("db_username"),
		"db_url":            r.FormValue("db_url"),
	}

	renderErr := func(msg string) {
		formOverrides["error"] = msg
		h.render(w, r, "install.html", "", h.buildInstallViewData(r, formOverrides))
	}

	if siteName == "" || adminEmail == "" || !strings.Contains(adminEmail, "@") || len(adminPass) < 8 {
		renderErr("Site name, valid email, and password (min 8 chars) are required.")
		return
	}
	if adminPassConfirm != "" && adminPass != adminPassConfirm {
		renderErr("Password confirmation does not match.")
		return
	}

	newCfg, needsReconfig, err := h.buildTargetConfigFromInstallForm(r)
	if err != nil {
		renderErr(err.Error())
		return
	}

	seedOpts := db.SeedOptions{
		SiteName:        siteName,
		SiteDescription: siteDesc,
		SiteLanguage:    siteLanguage,
		ActiveTheme:     themeSlug,
		AdminEmail:      adminEmail,
		AdminName:       adminName,
		AdminPassword:   adminPass,
		WithDemo:        withDemo,
	}

	// Fast path: default local storage & default DB (no config.json reconfiguration needed)
	if !needsReconfig {
		adminID, err := h.DB.SeedInitial(seedOpts)
		if err != nil {
			renderErr(core.PublicError(h.Config, "Failed to initialize database.", err))
			return
		}
		if themeSlug != "" {
			_, _ = h.ThemeLoader.Activate(themeSlug, true)
		}
		_, _ = h.Auth.CreateSession(w, r, adminID)
		setFlash(w, r, "success", "TypeDock installed successfully!")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}

	// Reconfigure path: external storage directory and/or custom database engine.
	// Only chmod if we created DataDir ourselves to avoid mutating permissions on pre-existing shared dirs.
	_, statErr := os.Stat(newCfg.DataDir)
	createdNewDataDir := os.IsNotExist(statErr)
	if err := newCfg.EnsureDirs(); err != nil {
		renderErr(core.PublicError(h.Config, "Failed to create storage directories.", err))
		return
	}
	if createdNewDataDir {
		if err := os.Chmod(newCfg.DataDir, 0o700); err != nil {
			slog.Warn("install chmod data dir failed", "dir", newCfg.DataDir, "err", err)
		}
	}

	// Persist stable secrets into the new DataDir as well
	if secBytes, err := json.MarshalIndent(map[string]string{
		"app_key":        newCfg.AppKey,
		"session_secret": newCfg.SessionSecret,
	}, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(newCfg.DataDir, ".secrets.json"), secBytes, 0o600)
	}

	newDB, err := db.Open(newCfg)
	if err != nil {
		slog.Error("install open db failed", "driver", newCfg.DBDriver, "err", err)
		renderErr(core.PublicError(h.Config, "Failed to connect to database.", err))
		return
	}
	if _, err := newDB.Migrate(); err != nil {
		_ = newDB.Close()
		slog.Error("install migrate failed", "err", err)
		renderErr(core.PublicError(h.Config, "Database migration failed.", err))
		return
	}
	adminID, err := newDB.SeedInitial(seedOpts)
	if err != nil {
		_ = newDB.Close()
		slog.Error("install seed failed", "err", err)
		renderErr(core.PublicError(h.Config, "Database seed failed.", err))
		return
	}
	if themeSlug != "" {
		newSiteSvc := content.NewSiteService(newDB)
		newSlotSvc := component.NewSlotService(newDB)
		newThemeLoader := theme.NewLoader(newCfg.ThemesDir, newSiteSvc, newSlotSvc)
		_, _ = newThemeLoader.Activate(themeSlug, true)
	}

	// Two-tier config persistence:
	// - Full config (including DB credentials & secrets) is written to <DataDir>/config.json (0600, outside webroot)
	// - <RootDir>/config.json receives ONLY a secret-free pointer (data_dir) so webroot exposure never leaks secrets!
	if err := core.WriteSplitConfig(h.Config.RootDir, newCfg); err != nil {
		_ = newDB.Close()
		slog.Error("install write config failed", "err", err)
		renderErr(core.PublicError(h.Config, "Installed database, but failed to write configuration.", err))
		return
	}
	_ = newDB.Close()

	// Hot-reload the live router/DB in-process so the next request lands cleanly on the new DB
	var activeAuth *auth.Service
	if h.OnConfigReload != nil {
		reloadedAuth, reloadErr := h.OnConfigReload()
		if reloadErr != nil {
			slog.Error("install live reload failed", "err", reloadErr)
			renderErr(core.PublicError(h.Config, "Configuration saved, but live reload failed (restart process to activate).", reloadErr))
			return
		}
		activeAuth = reloadedAuth
	} else {
		// Fallback (e.g. unit tests without hot-reload wrapper): reopen DB to issue session
		reopened, err := db.Open(newCfg)
		if err == nil {
			defer reopened.Close()
			activeAuth = auth.NewService(reopened, newCfg.SessionSecret)
		}
	}

	if activeAuth != nil && adminID != "" {
		_, _ = activeAuth.CreateSession(w, r, adminID)
	}
	setFlash(w, r, "success", fmt.Sprintf("TypeDock installed! (DB: %s, Storage: %s)", newCfg.DBDriver, newCfg.DataDir))
	http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
}
