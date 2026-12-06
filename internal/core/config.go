package core

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var Version = "0.1.0-dev"

// Config holds runtime configuration loaded from config.json and environment variables.
// Environment variables always override values from config.json.
type Config struct {
	AppEnv            string `json:"app_env"`
	AppDebug          bool   `json:"app_debug"`
	AppURL            string `json:"app_url"`
	AppBasePath       string `json:"app_base_path"`
	AppKey            string `json:"app_key"`
	SessionSecret     string `json:"session_secret"`
	DBDriver          string `json:"db_driver"`
	DBSQLitePath      string `json:"db_sqlite_path"`
	DBHost            string `json:"db_host"`
	DBPort            int    `json:"db_port"`
	DBDatabase        string `json:"db_database"`
	DBUsername        string `json:"db_username"`
	DBPassword        string `json:"db_password"`
	DBURL             string `json:"db_url"`
	DBAuthToken       string `json:"db_auth_token"`
	UpdateManifestURL string `json:"update_manifest_url"`
	UpdatePublicKey   string `json:"update_public_key"`
	RootDir           string `json:"-"`
	DataDir           string `json:"data_dir"`
	PublicDir         string `json:"public_dir"`
	ThemesDir         string `json:"themes_dir"`
	PluginsDir        string `json:"plugins_dir"`
	EmbedsDir         string `json:"embeds_dir"`
	UploadMaxBytes    int64  `json:"upload_max_bytes"`
	SkipStartupInit   bool   `json:"skip_startup_init"`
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

// LoadConfig loads configuration from rootDir/config.json (if present) and applies
// environment variable overrides and optional explicit dataDir override.
func LoadConfig(rootDir, dataDirOverride string) (*Config, error) {
	cfg := DefaultConfig(rootDir)

	cfgPath := filepath.Join(cfg.RootDir, "config.json")
	if raw, err := os.ReadFile(cfgPath); err == nil {
		if err := json.Unmarshal(raw, cfg); err != nil {
			return nil, err
		}
	}

	if dataDirOverride != "" {
		absData, err := filepath.Abs(dataDirOverride)
		if err == nil {
			cfg.DataDir = absData
		} else {
			cfg.DataDir = dataDirOverride
		}
		if os.Getenv("DB_SQLITE_PATH") == "" {
			cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
		}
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
	if v := os.Getenv("TYPEDOCK_DATA_DIR"); v != "" && dataDirOverride == "" {
		cfg.DataDir = v
		if os.Getenv("DB_SQLITE_PATH") == "" {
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
	if cfg.DBSQLitePath == "" {
		cfg.DBSQLitePath = filepath.Join(cfg.DataDir, "cms.db")
	} else if !filepath.IsAbs(cfg.DBSQLitePath) && cfg.DBSQLitePath != ":memory:" && !strings.HasPrefix(cfg.DBSQLitePath, "file:") {
		cfg.DBSQLitePath = filepath.Join(cfg.RootDir, cfg.DBSQLitePath)
	}

	if cfg.AppKey == "" || cfg.SessionSecret == "" {
		loadOrPersistSecrets(cfg)
	}

	return cfg, nil
}

// EnsureDirs creates required runtime directories.
func (c *Config) EnsureDirs() error {
	dirs := []string{
		c.DataDir,
		filepath.Join(c.DataDir, "cache"),
		filepath.Join(c.DataDir, "logs"),
		filepath.Join(c.DataDir, "sessions"),
		filepath.Join(c.DataDir, "backups"),
		filepath.Join(c.PublicDir, "uploads"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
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
	_, _ = rand.Read(b)
	return "base64:" + base64.StdEncoding.EncodeToString(b)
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
		_ = os.MkdirAll(cfg.DataDir, 0o755)
		if b, err := json.MarshalIndent(stored, "", "  "); err == nil {
			_ = os.WriteFile(secPath, b, 0o600)
		}
	}
}

// WriteConfig persists cfg to path (typically <RootDir>/config.json) with mode 0600.
func WriteConfig(path string, cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
			probe := filepath.Join(cur, ".td-write-probe-"+GenerateKey()[:8])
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
