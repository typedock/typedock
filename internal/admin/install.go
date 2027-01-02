package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/theme"
)

var (
	installSubmitMu   sync.Mutex
	installUploadIDRe = regexp.MustCompile(`^[a-fA-F0-9-]{8,64}$`)
)

const (
	installBackupChunkMaxBytes int64 = 4 << 20    // 4 MiB per chunk
	installBackupTotalMaxBytes int64 = 1024 << 20 // 1 GiB max total upload
)

type envCheck struct {
	Label  string
	Value  string
	Status string // "ok" | "warn" | "error"
}

// checkAlreadyInstalled checks if users already exist or another worker already
// completed installation in the shared RootDir, failing CLOSED on errors so
// transient outages or stale worker state can NEVER reopen /admin/install.
func (h *Handler) checkAlreadyInstalled() (installed bool, dbErr error) {
	if h.Config != nil && h.Config.RootDir != "" {
		markerPath := filepath.Join(h.Config.RootDir, ".installed")
		if _, err := os.Stat(markerPath); err == nil {
			if h.needsInstallConfigReload() && h.OnConfigReload != nil {
				if _, rErr := h.OnConfigReload(); rErr != nil {
					slog.Warn("install check reload failed", "err", rErr)
				}
			}
			return true, nil
		} else if !os.IsNotExist(err) {
			return true, err
		}
		// Also check if another worker wrote a split config pointing to a different storage/DB.
		if _, cfgStatErr := os.Stat(filepath.Join(h.Config.RootDir, "config.json")); cfgStatErr == nil {
			if reloaded, err := core.LoadConfig(h.Config.RootDir, ""); err == nil && reloaded != nil {
				if reloaded.DataDir != h.Config.DataDir || reloaded.DBDriver != h.Config.DBDriver || reloaded.DBSQLitePath != h.Config.DBSQLitePath {
					if h.OnConfigReload != nil {
						if _, rErr := h.OnConfigReload(); rErr != nil {
							slog.Warn("install check config reload failed", "err", rErr)
						}
					}
					return true, nil
				}
			}
		}
	}
	has, err := h.DB.HasUsers()
	if err != nil {
		return true, err
	}
	return has, nil
}

func writeInstallMarker(rootDir string) error {
	if strings.TrimSpace(rootDir) == "" {
		return nil
	}
	markerPath := filepath.Join(rootDir, ".installed")
	return os.WriteFile(markerPath, []byte(core.NowUTC()+"\n"), 0o600)
}

func acquireInstallLock(rootDir string) (func(), error) {
	if strings.TrimSpace(rootDir) == "" {
		return func() {}, nil
	}
	lockPath := filepath.Join(rootDir, ".install.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if closeErr := f.Close(); closeErr != nil {
		if rmErr := os.Remove(lockPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return nil, errors.Join(closeErr, rmErr)
		}
		return nil, closeErr
	}
	return func() {
		if rmErr := os.Remove(lockPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("failed to remove install lock file", "path", lockPath, "err", rmErr)
		}
	}, nil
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
		"hide_sidebar":          true,
		"checks":                checks,
		"themes":                themes,
		"local_data_dir":        localDataDir,
		"local_under_public":    underPublic,
		"suggested_ext_dir":     suggestedExt,
		"ext_dir_writable":      extWritable,
		"root_writable":         rootWritable,
		"storage_mode":          "local",
		"external_data_dir":     suggestedExt,
		"db_driver":             h.Config.DBDriver,
		"db_host":               h.Config.DBHost,
		"db_port":               h.Config.DBPort,
		"db_database":           h.Config.DBDatabase,
		"db_username":           h.Config.DBUsername,
		"db_url":                h.Config.DBURL,
		"site_name":             "My TypeDock Site",
		"site_description":      "Fast, declarative CMS powered by Go",
		"site_language":         "en",
		"common_public_locales": i18n.CommonPublicLocales,
		"selected_theme":        "default",
		"admin_name":            "Admin",
		"admin_email":           "",
		"with_demo":             true,
		"install_mode":          "new",
		"server_backups":        h.listInstallServerBackups(),
	}
	for k, v := range overrides {
		data[k] = v
	}
	return data
}

func (h *Handler) listInstallServerBackups() []string {
	if h.Config == nil {
		return nil
	}
	entries, err := os.ReadDir(h.Config.BackupsDir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "install-") || !strings.HasSuffix(strings.ToLower(name), ".zip") {
			continue
		}
		out = append(out, name)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out
}

func boolStatus(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}

func (h *Handler) handleInstallGet(w http.ResponseWriter, r *http.Request) {
	if !h.allowsWebInstaller() {
		http.Error(w, fmt.Sprintf("Web installer is disabled in %s mode. Initialize the site using TYPEDOCK_ADMIN_EMAIL / TYPEDOCK_ADMIN_PASSWORD or `-cli migrate` and `-cli seed`.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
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
	var overrides map[string]any
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("install_mode")), "restore") {
		overrides = map[string]any{"install_mode": "restore"}
	}
	h.render(w, r, "install.html", "", h.buildInstallViewData(r, overrides))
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
	if !h.allowsWebInstaller() {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": fmt.Sprintf("Web installer is disabled in %s mode.", h.runtimeModeName())})
		return
	}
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
	if !h.allowsWebInstaller() {
		http.Error(w, fmt.Sprintf("Web installer is disabled in %s mode. Initialize the site using TYPEDOCK_ADMIN_EMAIL / TYPEDOCK_ADMIN_PASSWORD or `-cli migrate` and `-cli seed`.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	installSubmitMu.Lock()
	defer installSubmitMu.Unlock()

	var releaseLock func()
	if h.Config != nil && h.Config.RootDir != "" {
		var lockErr error
		releaseLock, lockErr = acquireInstallLock(h.Config.RootDir)
		if lockErr != nil {
			http.Error(w, "Installation is already in progress in another worker.", http.StatusConflict)
			return
		}
		defer releaseLock()
	}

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

	if strings.EqualFold(strings.TrimSpace(r.FormValue("install_mode")), "restore") {
		h.handleInstallRestorePost(w, r)
		return
	}

	siteName := strings.TrimSpace(r.FormValue("site_name"))
	siteDesc := strings.TrimSpace(r.FormValue("site_description"))
	rawSiteLanguage := strings.TrimSpace(r.PostFormValue("site_language"))
	siteLanguageCustom := strings.TrimSpace(r.PostFormValue("site_language_custom"))
	siteLanguage := rawSiteLanguage
	if rawSiteLanguage == "__custom__" {
		siteLanguage = siteLanguageCustom
	}
	if siteLanguage == "" && rawSiteLanguage != "__custom__" {
		siteLanguage = "en"
	}
	themeSlug := strings.TrimSpace(r.FormValue("theme"))
	adminName := strings.TrimSpace(r.FormValue("admin_name"))
	adminEmail := strings.TrimSpace(r.FormValue("admin_email"))
	adminPass := r.FormValue("admin_password")
	adminPassConfirm := r.FormValue("admin_password_confirm")
	withDemo := r.FormValue("with_demo") == "1"

	formOverrides := map[string]any{
		"site_name":            siteName,
		"site_description":     siteDesc,
		"site_language":        rawSiteLanguage,
		"site_language_custom": siteLanguageCustom,
		"selected_theme":       themeSlug,
		"admin_name":           adminName,
		"admin_email":          adminEmail,
		"with_demo":            withDemo,
		"storage_mode":         r.FormValue("storage_mode"),
		"external_data_dir":    r.FormValue("external_data_dir"),
		"db_driver":            r.FormValue("db_driver"),
		"db_host":              r.FormValue("db_host"),
		"db_port":              r.FormValue("db_port"),
		"db_database":          r.FormValue("db_database"),
		"db_username":          r.FormValue("db_username"),
		"db_url":               r.FormValue("db_url"),
	}

	renderErr := func(msg string) {
		formOverrides["error"] = msg
		h.render(w, r, "install.html", "", h.buildInstallViewData(r, formOverrides))
	}

	if siteName == "" || adminEmail == "" || !strings.Contains(adminEmail, "@") || len(adminPass) < 8 {
		renderErr("Site name, valid email, and password (min 8 chars) are required.")
		return
	}
	if !content.ValidPublicLocale(i18n.Normalize(siteLanguage)) {
		renderErr("Enter a valid public site language code (BCP 47, up to 10 characters, e.g. en, ja, fr, zh-tw).")
		return
	}
	siteLanguage = i18n.Normalize(siteLanguage)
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

	if err := checkInstallSecretsCompatibility(newCfg.DataDir, newCfg.AppKey, newCfg.SessionSecret); err != nil {
		slog.Error("install secrets check failed", "dir", newCfg.DataDir, "err", err)
		renderErr(core.PublicError(h.Config, "Existing storage directory contains incompatible secrets.", err))
		return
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
	if err := persistInstallSecrets(newCfg.DataDir, newCfg.AppKey, newCfg.SessionSecret); err != nil {
		closeInstallDB(newDB)
		slog.Error("install persist secrets failed", "dir", newCfg.DataDir, "err", err)
		renderErr(core.PublicError(h.Config, "Failed to save storage secrets.", err))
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
	if err := writeInstallMarker(h.Config.RootDir); err != nil {
		slog.Warn("install write marker failed", "err", err)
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

func (h *Handler) handleInstallBackupUpload(w http.ResponseWriter, r *http.Request) {
	if !h.allowsLocalBackup() {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": fmt.Sprintf("Backup restore via installer is disabled in %s mode. Restore the database and object storage directly.", h.runtimeModeName())})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	installed, dbErr := h.checkAlreadyInstalled()
	if dbErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "database temporarily unavailable"})
		return
	}
	if installed {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "already installed"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, installBackupChunkMaxBytes+1<<20)
	if err := r.ParseMultipartForm(installBackupChunkMaxBytes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid upload chunk"})
		return
	}

	uploadID := strings.TrimSpace(r.FormValue("upload_id"))
	if !installUploadIDRe.MatchString(uploadID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid upload_id"})
		return
	}
	chunkIndex, err := strconv.Atoi(strings.TrimSpace(r.FormValue("chunk_index")))
	if err != nil || chunkIndex < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid chunk_index"})
		return
	}
	totalChunks, err := strconv.Atoi(strings.TrimSpace(r.FormValue("total_chunks")))
	if err != nil || totalChunks < 1 || totalChunks > 512 || chunkIndex >= totalChunks {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid total_chunks"})
		return
	}

	file, _, err := r.FormFile("chunk")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing chunk file"})
		return
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			slog.Debug("close upload chunk reader", "err", closeErr)
		}
	}()

	backupsDir := h.Config.BackupsDir()
	if err := os.MkdirAll(backupsDir, 0o700); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to prepare backups directory"})
		return
	}
	partPath := filepath.Join(backupsDir, ".install-upload-"+uploadID+".part")
	flags := os.O_CREATE | os.O_WRONLY
	if chunkIndex == 0 {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	dst, err := os.OpenFile(partPath, flags, 0o600)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to stage upload chunk"})
		return
	}
	fi, statErr := dst.Stat()
	if statErr != nil {
		if closeErr := dst.Close(); closeErr != nil {
			slog.Debug("close staged upload after stat failure", "err", closeErr)
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to stat staged upload"})
		return
	}
	if fi.Size() > installBackupTotalMaxBytes {
		if closeErr := dst.Close(); closeErr != nil {
			slog.Debug("close oversized staged upload", "err", closeErr)
		}
		removeInstallTemp(partPath)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "backup archive exceeds maximum size"})
		return
	}
	n, copyErr := io.Copy(dst, io.LimitReader(file, installBackupChunkMaxBytes+1))
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		removeInstallTemp(partPath)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to write upload chunk"})
		return
	}
	if n > installBackupChunkMaxBytes || fi.Size()+n > installBackupTotalMaxBytes {
		removeInstallTemp(partPath)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "chunk or total backup size exceeded"})
		return
	}

	if chunkIndex < totalChunks-1 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"done":        false,
			"chunk_index": chunkIndex,
		})
		return
	}

	stagedName := "install-" + uploadID + ".zip"
	finalPath := filepath.Join(backupsDir, stagedName)
	if err := os.Rename(partPath, finalPath); err != nil {
		removeInstallTemp(partPath)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to finalize uploaded backup"})
		return
	}

	manifest, err := backup.VerifyArchive(finalPath)
	if err != nil {
		removeInstallTemp(finalPath)
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid backup archive: " + err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"done":        true,
		"staged_file": stagedName,
		"manifest":    manifest,
	})
}

func (h *Handler) handleInstallBackupInspect(w http.ResponseWriter, r *http.Request) {
	if !h.allowsLocalBackup() {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": fmt.Sprintf("Backup restore via installer is disabled in %s mode.", h.runtimeModeName())})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	installed, dbErr := h.checkAlreadyInstalled()
	if dbErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "database temporarily unavailable"})
		return
	}
	if installed {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "already installed"})
		return
	}

	name := strings.TrimSpace(r.FormValue("filename"))
	zipPath, err := h.resolveInstallBackupFile(name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	manifest, err := backup.VerifyArchive(zipPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid backup archive: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"staged_file": filepath.Base(zipPath),
		"manifest":    manifest,
	})
}

func (h *Handler) resolveInstallBackupFile(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("please upload or select a backup ZIP archive")
	}
	clean := filepath.Base(name)
	if clean != name || strings.HasPrefix(clean, ".") || !strings.HasSuffix(strings.ToLower(clean), ".zip") {
		return "", errors.New("invalid backup filename")
	}
	fullPath := filepath.Join(h.Config.BackupsDir(), clean)
	fi, err := os.Stat(fullPath)
	if err != nil || fi.IsDir() {
		return "", errors.New("backup archive not found on server")
	}
	return fullPath, nil
}

func (h *Handler) handleInstallRestorePost(w http.ResponseWriter, r *http.Request) {
	if !h.allowsLocalBackup() {
		http.Error(w, fmt.Sprintf("Backup restore via installer is disabled in %s mode. Restore the database and object storage directly.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission", http.StatusBadRequest)
		return
	}

	adminName := strings.TrimSpace(r.FormValue("admin_name"))
	if adminName == "" {
		adminName = "Admin"
	}
	adminEmail := strings.TrimSpace(r.FormValue("admin_email"))
	adminPass := r.FormValue("admin_password")
	adminPassConfirm := r.FormValue("admin_password_confirm")
	backupFile := strings.TrimSpace(r.FormValue("backup_file"))
	rewriteURLs := r.FormValue("rewrite_urls") == "1"

	formOverrides := map[string]any{
		"install_mode":      "restore",
		"backup_file":       backupFile,
		"admin_name":        adminName,
		"admin_email":       adminEmail,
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

	zipPath, err := h.resolveInstallBackupFile(backupFile)
	if err != nil {
		renderErr(err.Error())
		return
	}

	// Preflight archive integrity before mutating storage or database state.
	manifest, err := backup.VerifyArchive(zipPath)
	if err != nil {
		renderErr("Invalid backup archive: " + err.Error())
		return
	}

	components := []backup.Component{}
	if rawVals := r.Form["restore_components"]; len(rawVals) > 0 {
		parsed, pErr := backup.ParseComponents(strings.Join(rawVals, ","))
		if pErr != nil {
			renderErr(pErr.Error())
			return
		}
		components = parsed
	} else {
		for _, c := range manifest.Components {
			if c != backup.ComponentUsers && c != backup.ComponentMail && c != backup.ComponentSecrets {
				components = append(components, c)
			}
		}
	}
	if len(components) == 0 {
		renderErr("No components selected to restore. Please select at least one component.")
		return
	}

	restoreUsers := backup.HasComponent(components, backup.ComponentUsers)
	if !restoreUsers {
		if adminEmail == "" || !strings.Contains(adminEmail, "@") || len(adminPass) < 8 {
			renderErr("Valid admin email and password (min 8 chars) are required when not restoring users from backup.")
			return
		}
		if adminPassConfirm != "" && adminPass != adminPassConfirm {
			renderErr("Password confirmation does not match.")
			return
		}
	}

	newCfg, needsReconfig, err := h.buildTargetConfigFromInstallForm(r)
	if err != nil {
		renderErr(err.Error())
		return
	}

	targetDB := h.DB
	targetCfg := h.Config
	if needsReconfig {
		_, statErr := os.Stat(newCfg.DataDir)
		createdNewDataDir := os.IsNotExist(statErr)
		if err := newCfg.EnsureDirs(); err != nil {
			renderErr(core.PublicError(h.Config, "Failed to create storage directories.", err))
			return
		}
		if createdNewDataDir {
			if err := os.Chmod(newCfg.DataDir, 0o700); err != nil {
				slog.Warn("install restore chmod data dir failed", "dir", newCfg.DataDir, "err", err)
			}
		}
		if err := checkInstallSecretsCompatibility(newCfg.DataDir, newCfg.AppKey, newCfg.SessionSecret); err != nil {
			slog.Error("install restore secrets check failed", "dir", newCfg.DataDir, "err", err)
			renderErr(core.PublicError(h.Config, "Existing storage directory contains incompatible secrets.", err))
			return
		}
		opened, err := db.Open(newCfg)
		if err != nil {
			renderErr(core.PublicError(h.Config, "Failed to connect to database.", err))
			return
		}
		if _, err := opened.Migrate(); err != nil {
			closeInstallDB(opened)
			renderErr(core.PublicError(h.Config, "Database migration failed.", err))
			return
		}
		if err := persistInstallSecrets(newCfg.DataDir, newCfg.AppKey, newCfg.SessionSecret); err != nil {
			closeInstallDB(opened)
			slog.Error("install restore persist secrets failed", "dir", newCfg.DataDir, "err", err)
			renderErr(core.PublicError(h.Config, "Failed to save storage secrets.", err))
			return
		}
		targetDB = opened
		targetCfg = newCfg
	}

	targetURL := strings.TrimRight(strings.TrimSpace(targetCfg.AppURL), "/")
	if targetURL == "" {
		scheme := "http"
		if core.IsHTTPS(r) {
			scheme = "https"
		}
		if r.Host != "" {
			targetURL = scheme + "://" + r.Host + core.BasePath(r.Context())
		}
	}

	// Run restore BEFORE creating any fresh admin user so that if restore fails (e.g. filesystem
	// conflict), HasUsers() remains false and /admin/install stays open for retries.
	// Force: true is safe here because checkAlreadyInstalled() already confirmed zero users
	// under installSubmitMu, and allows cleanly retrying after a failed prior attempt.
	res, err := backup.Restore(r.Context(), targetCfg, targetDB, zipPath, backup.RestoreOptions{
		Components:      components,
		Force:           true,
		DefaultAuthorID: "",
		NewURL:          targetURL,
		RewriteURLs:     rewriteURLs,
	})
	if err != nil {
		if restoreUsers {
			// Best-effort rollback of any partially inserted users so the wizard remains retryable.
			if _, delErr := targetDB.ExecContext(r.Context(), `DELETE FROM api_keys`); delErr != nil {
				slog.Debug("cleanup api_keys after failed restore", "err", delErr)
			}
			if _, delErr := targetDB.ExecContext(r.Context(), `DELETE FROM users`); delErr != nil {
				slog.Debug("cleanup users after failed restore", "err", delErr)
			}
		}
		if needsReconfig {
			closeInstallDB(targetDB)
		}
		renderErr(core.PublicError(h.Config, "Backup restore failed.", err))
		return
	}

	var adminID string
	if !restoreUsers {
		targetAuth := auth.NewService(targetDB, targetCfg.SessionSecret)
		targetAuth.SetEncryptionKey(targetCfg.AppKey)
		slug := strings.ToLower(strings.ReplaceAll(adminName, " ", "-"))
		if slug == "" {
			slug = "admin"
		}
		u, err := targetAuth.CreateUser(adminEmail, adminName, adminPass, "admin", slug)
		if err != nil {
			if needsReconfig {
				closeInstallDB(targetDB)
			}
			renderErr(core.PublicError(h.Config, "Failed to create initial admin account.", err))
			return
		}
		adminID = u.ID
		// Assign restored content/media with NULL author references to the newly created admin.
		for _, stmt := range []string{
			`UPDATE posts SET author_id = ? WHERE author_id IS NULL`,
			`UPDATE post_revisions SET author_id = ? WHERE author_id IS NULL`,
			`UPDATE media SET uploaded_by = ? WHERE uploaded_by IS NULL`,
		} {
			if _, uErr := targetDB.ExecContext(r.Context(), stmt, adminID); uErr != nil {
				slog.Warn("assign restored ownership to new admin failed", "err", uErr)
			}
		}
	}

	// Clean up wizard-uploaded staged archive (keep user-placed FTP archives untouched).
	if strings.HasPrefix(filepath.Base(zipPath), "install-") {
		removeInstallTemp(zipPath)
	}

	var activeAuth *auth.Service
	if needsReconfig {
		if err := core.WriteSplitConfig(h.Config.RootDir, targetCfg); err != nil {
			closeInstallDB(targetDB)
			renderErr(core.PublicError(h.Config, "Backup restored, but failed to write configuration.", err))
			return
		}
		if err := writeInstallMarker(h.Config.RootDir); err != nil {
			slog.Warn("install restore write marker failed", "err", err)
		}
		closeInstallDB(targetDB)

		if h.OnConfigReload != nil {
			reloadedAuth, reloadErr := h.OnConfigReload()
			if reloadErr != nil {
				renderErr(core.PublicError(h.Config, "Backup restored and config saved, but live reload failed (restart process to activate).", reloadErr))
				return
			}
			activeAuth = reloadedAuth
		} else if reopened, err := db.Open(targetCfg); err == nil {
			defer closeInstallDB(reopened)
			activeAuth = auth.NewService(reopened, targetCfg.SessionSecret)
		}
	} else {
		activeAuth = h.Auth
		if h.Site != nil {
			h.Site.InvalidateCache()
		}
		if h.OnConfigReload != nil {
			if reloadedAuth, reloadErr := h.OnConfigReload(); reloadErr == nil && reloadedAuth != nil {
				activeAuth = reloadedAuth
			}
		}
	}

	flashMsg := fmt.Sprintf("Backup restored successfully! (%d files restored)", res.RestoredFiles)
	if len(res.Warnings) > 0 {
		flashMsg += " — " + strings.Join(res.Warnings, " ")
	}
	setFlash(w, r, "success", flashMsg)

	if !restoreUsers && activeAuth != nil && adminID != "" {
		if _, sessErr := activeAuth.CreateSession(w, r, adminID); sessErr != nil {
			slog.Warn("install restore create session failed", "err", sessErr)
		}
		http.Redirect(w, r, core.URL(r.Context(), "/admin/dashboard"), http.StatusFound)
		return
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/login"), http.StatusFound)
}

func removeInstallTemp(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("remove temporary install file failed", "path", path, "err", err)
	}
}

func (h *Handler) needsInstallConfigReload() bool {
	if h.Config == nil || h.Config.RootDir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(h.Config.RootDir, "config.json")); err == nil {
		if reloaded, err := core.LoadConfig(h.Config.RootDir, ""); err == nil && reloaded != nil {
			if reloaded.DataDir != h.Config.DataDir || reloaded.DBDriver != h.Config.DBDriver || reloaded.DBSQLitePath != h.Config.DBSQLitePath {
				return true
			}
		}
	}
	if h.DB != nil {
		has, err := h.DB.HasUsers()
		if err == nil && !has {
			return true
		}
	}
	return false
}

func checkInstallSecretsCompatibility(dataDir, appKey, sessionSecret string) error {
	secPath := filepath.Join(dataDir, ".secrets.json")
	raw, err := os.ReadFile(secPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read existing secrets file %s: %w", secPath, err)
	}
	var existing struct {
		AppKey        string `json:"app_key"`
		SessionSecret string `json:"session_secret"`
	}
	if err := json.Unmarshal(raw, &existing); err != nil {
		return fmt.Errorf("parse existing secrets file %s: %w", secPath, err)
	}
	if (existing.AppKey != "" && existing.AppKey != appKey) || (existing.SessionSecret != "" && existing.SessionSecret != sessionSecret) {
		return fmt.Errorf("existing secrets file %s has different keys; refusing to overwrite", secPath)
	}
	return nil
}

func persistInstallSecrets(dataDir, appKey, sessionSecret string) (err error) {
	if err := checkInstallSecretsCompatibility(dataDir, appKey, sessionSecret); err != nil {
		return err
	}
	secPath := filepath.Join(dataDir, ".secrets.json")
	if _, statErr := os.Stat(secPath); statErr == nil {
		return nil
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	secBytes, err := json.MarshalIndent(map[string]string{
		"app_key":        appKey,
		"session_secret": sessionSecret,
	}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(secPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return checkInstallSecretsCompatibility(dataDir, appKey, sessionSecret)
		}
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()
	if _, err := f.Write(secBytes); err != nil {
		return err
	}
	return nil
}

func closeInstallDB(d *db.DB) {
	if d == nil {
		return
	}
	if err := d.Close(); err != nil {
		slog.Debug("close install database failed", "err", err)
	}
}
