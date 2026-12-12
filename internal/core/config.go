package core

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var Version = "0.1.0-dev"

// Config holds runtime configuration loaded from config.json and environment variables.
// Environment variables always override values from config.json.
type Config struct {
	AppEnv            string   `json:"app_env,omitempty"`
	AppDebug          bool     `json:"app_debug,omitempty"`
	AppURL            string   `json:"app_url,omitempty"`
	AppBasePath       string   `json:"app_base_path,omitempty"`
	AppKey            string   `json:"app_key,omitempty"`
	SessionSecret     string   `json:"session_secret,omitempty"`
	DBDriver          string   `json:"db_driver,omitempty"`
	DBSQLitePath      string   `json:"db_sqlite_path,omitempty"`
	DBHost            string   `json:"db_host,omitempty"`
	DBPort            int      `json:"db_port,omitempty"`
	DBDatabase        string   `json:"db_database,omitempty"`
	DBUsername        string   `json:"db_username,omitempty"`
	DBPassword        string   `json:"db_password,omitempty"`
	DBURL             string   `json:"db_url,omitempty"`
	DBAuthToken       string   `json:"db_auth_token,omitempty"`
	UpdateManifestURL string   `json:"update_manifest_url,omitempty"`
	UpdatePublicKey   string   `json:"update_public_key,omitempty"`
	UpdatePublicKeys  []string `json:"update_public_keys,omitempty"`
	TrustedProxies    []string `json:"trusted_proxies,omitempty"`
	RootDir           string   `json:"-"`
	DataDir           string   `json:"data_dir,omitempty"`
	PublicDir         string   `json:"public_dir,omitempty"`
	ThemesDir         string   `json:"themes_dir,omitempty"`
	PluginsDir        string   `json:"plugins_dir,omitempty"`
	EmbedsDir         string   `json:"embeds_dir,omitempty"`
	UploadMaxBytes    int64    `json:"upload_max_bytes,omitempty"`
	SkipStartupInit   bool     `json:"skip_startup_init,omitempty"`
}

// pointerConfig is written to <RootDir>/config.json when secrets & full config live
// safely in an external DataDir outside the webroot. It contains NO secrets.
type pointerConfig struct {
	DataDir         string `json:"data_dir"`
	AppBasePath     string `json:"app_base_path,omitempty"`
	SkipStartupInit bool   `json:"skip_startup_init,omitempty"`
}

// DefaultConfig returns sensible defaults rooted at rootDir.
func DefaultConfig(rootDir string) *Config {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		absRoot = rootDir
	}
	dataDir := filepath.Join(absRoot, "storage")
	publicDir := filepath.Join(absRoot, "public")
	if _, err := os.Stat(filepath.Join(publicDir, "admin")); err != nil {
		if _, errFlat := os.Stat(filepath.Join(absRoot, "admin")); errFlat == nil {
			publicDir = absRoot
		} else if _, errFcgi := os.Stat(filepath.Join(absRoot, "app.fcgi")); errFcgi == nil {
			publicDir = absRoot
		} else if _, errCgi := os.Stat(filepath.Join(absRoot, "app.cgi")); errCgi == nil {
			publicDir = absRoot
		}
	}
	return &Config{
		AppEnv:         "production",
		AppDebug:       false,
		AppURL:         "",
		AppBasePath:    "",
		DBDriver:       "sqlite",
		DBSQLitePath:   filepath.Join(dataDir, "cms.db"),
		DBHost:         "127.0.0.1",
		DBPort:         3306,
		RootDir:        absRoot,
		DataDir:        dataDir,
		PublicDir:      publicDir,
		ThemesDir:      filepath.Join(absRoot, "themes"),
		PluginsDir:     filepath.Join(absRoot, "plugins"),
		EmbedsDir:      filepath.Join(absRoot, "embeds"),
		UploadMaxBytes: 16 << 20, // 16 MiB
	}
}

// LoadConfig loads configuration using a two-tier lookup that keeps backward compatibility:
//  1. Explicit TYPEDOCK_CONFIG file (if set), else <RootDir>/config.json (may be a secret-free pointer or legacy full config)
//  2. Resolve DataDir (taking dataDirOverride / TYPEDOCK_DATA_DIR into account)
//  3. <DataDir>/config.json (authoritative full config with DB credentials, safely outside webroot)
//  4. Environment variable overrides
//  5. <DataDir>/.secrets.json for AppKey / SessionSecret fallback
func LoadConfig(rootDir, dataDirOverride string) (*Config, error) {
	cfg := DefaultConfig(rootDir)

	explicitSQLitePath := false
	tier2ExplicitSQLite := false

	primaryCfgPath := strings.TrimSpace(os.Getenv("TYPEDOCK_CONFIG"))
	if primaryCfgPath == "" {
		primaryCfgPath = filepath.Join(cfg.RootDir, "config.json")
	}
	if raw, err := os.ReadFile(primaryCfgPath); err == nil {
		if err := json.Unmarshal(raw, cfg); err != nil {
			return nil, err
		}
		if jsonHasNonEmptyString(raw, "db_sqlite_path") {
			explicitSQLitePath = true
		}
	}

	// Determine effective DataDir before checking <DataDir>/config.json
	if dataDirOverride != "" {
		if absData, err := filepath.Abs(dataDirOverride); err == nil {
			cfg.DataDir = absData
		} else {
			cfg.DataDir = dataDirOverride
		}
	} else if v := strings.TrimSpace(os.Getenv("TYPEDOCK_DATA_DIR")); v != "" {
		cfg.DataDir = v
	}
	if !filepath.IsAbs(cfg.DataDir) {
		cfg.DataDir = filepath.Join(cfg.RootDir, cfg.DataDir)
	}

	// Tier 2: load authoritative <DataDir>/config.json if present and distinct from primaryCfgPath
	dataCfgPath := filepath.Join(cfg.DataDir, "config.json")
	if filepath.Clean(dataCfgPath) != filepath.Clean(primaryCfgPath) {
		if raw, err := os.ReadFile(dataCfgPath); err == nil {
			if err := json.Unmarshal(raw, cfg); err != nil {
				return nil, fmt.Errorf("parse %s: %w", dataCfgPath, err)
			}
			if jsonHasNonEmptyString(raw, "db_sqlite_path") {
				explicitSQLitePath = true
				tier2ExplicitSQLite = true
			}
			// Re-apply explicit dataDirOverride if caller passed one
			if dataDirOverride != "" {
				if absData, err := filepath.Abs(dataDirOverride); err == nil {
					cfg.DataDir = absData
				} else {
					cfg.DataDir = dataDirOverride
				}
			}
		}
	}

	if dataDirOverride != "" && os.Getenv("DB_SQLITE_PATH") == "" && !tier2ExplicitSQLite {
		cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
		explicitSQLitePath = false
	}

	// Environment overrides
	if v := os.Getenv("APP_ENV"); v != "" {
		cfg.AppEnv = v
	}
	if v := os.Getenv("APP_DEBUG"); v != "" {
		cfg.AppDebug = v == "1" || strings.EqualFold(v, "true")
	}
	if v := os.Getenv("APP_URL"); v != "" {
		cfg.AppURL = strings.TrimRight(v, "/")
	}
	if v := os.Getenv("APP_BASE_PATH"); v != "" {
		cfg.AppBasePath = NormalizeBasePath(v)
	} else {
		cfg.AppBasePath = NormalizeBasePath(cfg.AppBasePath)
	}
	if v := os.Getenv("APP_KEY"); v != "" {
		cfg.AppKey = v
	}
	if v := os.Getenv("SESSION_SECRET"); v != "" {
		cfg.SessionSecret = v
	}
	if v := os.Getenv("DB_DRIVER"); v != "" {
		cfg.DBDriver = v
	}
	if v := os.Getenv("DB_SQLITE_PATH"); v != "" {
		cfg.DBSQLitePath = v
		explicitSQLitePath = true
	}
	if v := os.Getenv("DB_HOST"); v != "" {
		cfg.DBHost = v
	}
	if v := os.Getenv("DB_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 {
			cfg.DBPort = p
		}
	}
	if v := os.Getenv("DB_DATABASE"); v != "" {
		cfg.DBDatabase = v
	}
	if v := os.Getenv("DB_USERNAME"); v != "" {
		cfg.DBUsername = v
	}
	if v := os.Getenv("DB_PASSWORD"); v != "" {
		cfg.DBPassword = v
	}
	if v := os.Getenv("DB_URL"); v != "" {
		cfg.DBURL = v
	}
	if v := os.Getenv("DB_AUTH_TOKEN"); v != "" {
		cfg.DBAuthToken = v
	}
	if v := os.Getenv("UPDATE_MANIFEST_URL"); v != "" {
		cfg.UpdateManifestURL = v
	}
	if v := os.Getenv("UPDATE_PUBLIC_KEY"); v != "" {
		cfg.UpdatePublicKey = v
	}
	if v := strings.TrimSpace(os.Getenv("UPDATE_PUBLIC_KEYS")); v != "" {
		cfg.UpdatePublicKeys = splitCSVOrLines(v)
	}
	if v := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES")); v != "" {
		cfg.TrustedProxies = splitCSVOrLines(v)
	}
	if v := os.Getenv("TYPEDOCK_DATA_DIR"); v != "" && dataDirOverride == "" {
		cfg.DataDir = v
		if !explicitSQLitePath {
			cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
		}
	}
	if v := os.Getenv("TYPEDOCK_PUBLIC_DIR"); v != "" {
		cfg.PublicDir = v
	}
	if v := os.Getenv("TYPEDOCK_THEMES_DIR"); v != "" {
		cfg.ThemesDir = v
	}
	if v := os.Getenv("TYPEDOCK_PLUGINS_DIR"); v != "" {
		cfg.PluginsDir = v
	}
	if v := os.Getenv("TYPEDOCK_EMBEDS_DIR"); v != "" {
		cfg.EmbedsDir = v
	}
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_SKIP_STARTUP_INIT")); v != "" {
		cfg.SkipStartupInit = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}

	// Ensure relative paths are resolved against RootDir
	if !filepath.IsAbs(cfg.DataDir) {
		cfg.DataDir = filepath.Join(cfg.RootDir, cfg.DataDir)
	}
	if !filepath.IsAbs(cfg.PublicDir) {
		cfg.PublicDir = filepath.Join(cfg.RootDir, cfg.PublicDir)
	}
	if !filepath.IsAbs(cfg.ThemesDir) {
		cfg.ThemesDir = filepath.Join(cfg.RootDir, cfg.ThemesDir)
	}
	if !filepath.IsAbs(cfg.PluginsDir) {
		cfg.PluginsDir = filepath.Join(cfg.RootDir, cfg.PluginsDir)
	}
	if cfg.EmbedsDir == "" {
		cfg.EmbedsDir = filepath.Join(cfg.RootDir, "embeds")
	} else if !filepath.IsAbs(cfg.EmbedsDir) {
		cfg.EmbedsDir = filepath.Join(cfg.RootDir, cfg.EmbedsDir)
	}
	if cfg.DBSQLitePath == "" || !explicitSQLitePath {
		cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
	} else if !filepath.IsAbs(cfg.DBSQLitePath) && cfg.DBSQLitePath != ":memory:" && !strings.HasPrefix(cfg.DBSQLitePath, "file:") {
		cfg.DBSQLitePath = filepath.Join(cfg.RootDir, cfg.DBSQLitePath)
	}

	if cfg.AppKey == "" || cfg.SessionSecret == "" {
		loadOrPersistSecrets(cfg)
	}

	ConfigureTrustedProxies(cfg.TrustedProxies)

	return cfg, nil
}

func jsonHasNonEmptyString(raw []byte, key string) bool {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	v, ok := m[key]
	if !ok {
		return false
	}
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

func splitCSVOrLines(raw string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	}) {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// EnsureDirs creates required runtime directories.
// Private runtime directories under DataDir use 0700; public uploads uses 0755.
func (c *Config) EnsureDirs() error {
	privateDirs := []string{
		c.DataDir,
		filepath.Join(c.DataDir, "cache"),
		filepath.Join(c.DataDir, "logs"),
		filepath.Join(c.DataDir, "sessions"),
		filepath.Join(c.DataDir, "backups"),
	}
	for _, d := range privateDirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(c.PublicDir, "uploads"), 0o755); err != nil {
		return err
	}
	return nil
}

// UploadsDir returns the filesystem path where uploaded media files are stored.
func (c *Config) UploadsDir() string {
	return filepath.Join(c.PublicDir, "uploads")
}

// BackupsDir returns the filesystem path where site backup ZIP archives are stored.
func (c *Config) BackupsDir() string {
	return filepath.Join(c.DataDir, "backups")
}

// GenerateKey returns a 256-bit random key formatted as "base64:<encoded>".
func GenerateKey() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return "base64:" + base64.StdEncoding.EncodeToString(b)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}

type persistedSecrets struct {
	AppKey        string `json:"app_key"`
	SessionSecret string `json:"session_secret"`
}

// loadOrPersistSecrets ensures FastCGI worker restarts and concurrent workers
// share stable AppKey & SessionSecret without requiring manual config.json edits.
func loadOrPersistSecrets(cfg *Config) {
	secPath := filepath.Join(cfg.DataDir, ".secrets.json")
	var stored persistedSecrets
	if raw, err := os.ReadFile(secPath); err == nil {
		_ = json.Unmarshal(raw, &stored)
	}
	changed := false
	if cfg.AppKey == "" {
		if stored.AppKey != "" {
			cfg.AppKey = stored.AppKey
		} else {
			cfg.AppKey = GenerateKey()
			stored.AppKey = cfg.AppKey
			changed = true
		}
	}
	if cfg.SessionSecret == "" {
		if stored.SessionSecret != "" {
			cfg.SessionSecret = stored.SessionSecret
		} else {
			cfg.SessionSecret = GenerateKey()
			stored.SessionSecret = cfg.SessionSecret
			changed = true
		}
	}
	if changed && cfg.DataDir != "" {
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			slog.Warn("failed to create data dir for secrets", "dir", cfg.DataDir, "err", err)
		} else if b, err := json.MarshalIndent(stored, "", "  "); err == nil {
			if err := writeFileAtomic(secPath, b, 0o600); err != nil {
				slog.Warn("failed to persist secrets file", "path", secPath, "err", err)
			}
		}
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	// Use dot-prefixed random temp file so Apache/Nginx dotfile rules always deny access during write
	f, err := os.CreateTemp(dir, ".config-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	closed := false
	committed := false
	defer func() {
		if !closed {
			if closeErr := f.Close(); closeErr != nil {
				slog.Debug("close temp config file failed", "path", tmp, "err", closeErr)
			}
		}
		if !committed {
			if rmErr := os.Remove(tmp); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Debug("remove temp config file failed", "path", tmp, "err", rmErr)
			}
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	closed = true
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// WriteConfig persists cfg to path with mode 0600 atomically.
func WriteConfig(path string, cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic(path, b, 0o600)
}

// WriteSplitConfig persists all secrets and database credentials into <cfg.DataDir>/config.json
// (outside webroot when external storage is used), and writes ONLY a secret-free pointer
// (data_dir, app_base_path, skip_startup_init) to <rootDir>/config.json when rootDir is
// inside public_html or coincides with PublicDir.
func WriteSplitConfig(rootDir string, cfg *Config) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	// Write authoritative full config into DataDir/config.json (excluding app_key/session_secret
	// duplication is avoided if stored in .secrets.json, or kept safely inside 0700 DataDir)
	dataCfgPath := filepath.Join(cfg.DataDir, "config.json")
	if err := WriteConfig(dataCfgPath, cfg); err != nil {
		return err
	}

	rootCfgPath := filepath.Join(rootDir, "config.json")
	if filepath.Clean(rootCfgPath) == filepath.Clean(dataCfgPath) {
		return nil
	}

	// Write secret-free pointer to RootDir/config.json so FastCGI/CGI workers find DataDir
	// without ever placing DB passwords, tokens, or encryption keys under public_html.
	ptr := pointerConfig{
		DataDir:         cfg.DataDir,
		AppBasePath:     cfg.AppBasePath,
		SkipStartupInit: cfg.SkipStartupInit,
	}
	b, err := json.MarshalIndent(ptr, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic(rootCfgPath, b, 0o600)
}

// HasExposedRootSecrets reports whether <RootDir>/config.json resides in a web-accessible
// directory (PublicDir == RootDir or inside public_html) and currently contains sensitive
// credentials (app_key, session_secret, db_password, db_url, db_auth_token).
func (c *Config) HasExposedRootSecrets() bool {
	if c == nil || c.RootDir == "" {
		return false
	}
	inWebRoot := filepath.Clean(c.RootDir) == filepath.Clean(c.PublicDir) || IsUnderPublicHTML(c.RootDir)
	if !inWebRoot {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(c.RootDir, "config.json"))
	if err != nil {
		return false
	}
	var probe Config
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	return probe.AppKey != "" || probe.SessionSecret != "" || probe.DBPassword != "" || probe.DBURL != "" || probe.DBAuthToken != ""
}

// IsUnderPublicHTML returns true if path resides inside a public_html / htdocs / www directory.
func IsUnderPublicHTML(p string) bool {
	sl := strings.ToLower(filepath.ToSlash(p))
	for _, marker := range []string{"/public_html/", "/htdocs/", "/www/"} {
		if strings.Contains(sl, marker) || strings.HasSuffix(sl, strings.TrimSuffix(marker, "/")) {
			return true
		}
	}
	return false
}

// SuggestExternalDataDir proposes a secure storage directory outside public_html (when detected)
// or sibling to rootDir, and checks whether that location is writable.
func SuggestExternalDataDir(rootDir string) (suggested string, writable bool) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		absRoot = rootDir
	}
	baseName := filepath.Base(absRoot)
	if baseName == "" || baseName == "." || baseName == "/" {
		baseName = "typedock"
	}

	sl := filepath.ToSlash(absRoot)
	lower := strings.ToLower(sl)
	for _, marker := range []string{"/public_html/", "/htdocs/", "/www/"} {
		if idx := strings.Index(lower, marker); idx > 0 {
			parent := filepath.FromSlash(sl[:idx])
			cand := filepath.Join(parent, baseName+"-storage")
			return cand, CheckDirWritable(cand)
		}
	}

	cand := filepath.Join(filepath.Dir(absRoot), baseName+"-storage")
	return cand, CheckDirWritable(cand)
}

// CheckDirWritable verifies whether dir (or its nearest existing ancestor) can be written to.
func CheckDirWritable(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	cur := filepath.Clean(dir)
	for {
		fi, err := os.Stat(cur)
		if err == nil {
			if !fi.IsDir() {
				return false
			}
			probe := filepath.Join(cur, ".td-write-probe-"+randomHex(8))
			if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
				return false
			}
			_ = os.Remove(probe)
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}
