package core

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	AppEnv             string   `json:"app_env,omitempty"`
	AppDebug           bool     `json:"app_debug,omitempty"`
	AppURL             string   `json:"app_url,omitempty"`
	AppBasePath        string   `json:"app_base_path,omitempty"`
	AppKey             string   `json:"app_key,omitempty"`
	SessionSecret      string   `json:"session_secret,omitempty"`
	DBDriver           string   `json:"db_driver,omitempty"`
	DBSQLitePath       string   `json:"db_sqlite_path,omitempty"`
	DBHost             string   `json:"db_host,omitempty"`
	DBPort             int      `json:"db_port,omitempty"`
	DBDatabase         string   `json:"db_database,omitempty"`
	DBUsername         string   `json:"db_username,omitempty"`
	DBPassword         string   `json:"db_password,omitempty"`
	DBURL              string   `json:"db_url,omitempty"`
	DBAuthToken        string   `json:"db_auth_token,omitempty"`
	DBSocket           string   `json:"db_socket,omitempty"`
	DBTLS              string   `json:"db_tls,omitempty"`
	DBMaxOpenConns     int      `json:"db_max_open_conns,omitempty"`
	DBMaxIdleConns     int      `json:"db_max_idle_conns,omitempty"`
	Stateless          bool     `json:"stateless,omitempty"`
	MediaURI           string   `json:"media_uri,omitempty"`
	MediaBaseURL       string   `json:"media_base_url,omitempty"`
	S3Auth             string   `json:"s3_auth,omitempty"`
	S3Endpoint         string   `json:"s3_endpoint,omitempty"`
	S3Region           string   `json:"s3_region,omitempty"`
	S3AccessKey        string   `json:"s3_access_key,omitempty"`
	S3SecretKey        string   `json:"s3_secret_key,omitempty"`
	S3PathStyle        bool     `json:"s3_path_style,omitempty"`
	WorkDir            string   `json:"work_dir,omitempty"`
	UpdateManifestURL  string   `json:"update_manifest_url,omitempty"`
	UpdatePublicKey    string   `json:"update_public_key,omitempty"`
	UpdatePublicKeys   []string `json:"update_public_keys,omitempty"`
	RegistryURL        string   `json:"registry_url,omitempty"`
	RegistryPublicKeys []string `json:"registry_public_keys,omitempty"`
	TrustedProxies     []string `json:"trusted_proxies,omitempty"`
	RootDir            string   `json:"-"`
	DataDir            string   `json:"data_dir,omitempty"`
	PublicDir          string   `json:"public_dir,omitempty"`
	ThemesDir          string   `json:"themes_dir,omitempty"`
	PluginsDir         string   `json:"plugins_dir,omitempty"`
	EmbedsDir          string   `json:"embeds_dir,omitempty"`
	UploadMaxBytes     int64    `json:"upload_max_bytes,omitempty"`
	SkipStartupInit    bool     `json:"skip_startup_init,omitempty"`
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
		DBPort:         0,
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
		cfg.AppDebug = parseEnvBool(v)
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
	if cfg.DBPort <= 0 {
		switch strings.ToLower(strings.TrimSpace(cfg.DBDriver)) {
		case "postgres", "postgresql", "pgsql":
			cfg.DBPort = 5432
		default:
			cfg.DBPort = 3306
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
	if v := strings.TrimSpace(os.Getenv("DB_SOCKET")); v != "" {
		cfg.DBSocket = v
	}
	if v := strings.TrimSpace(os.Getenv("DB_TLS")); v != "" {
		cfg.DBTLS = v
	}
	if v := strings.TrimSpace(os.Getenv("DB_MAX_OPEN_CONNS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.DBMaxOpenConns = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("DB_MAX_IDLE_CONNS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.DBMaxIdleConns = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_STATELESS")); v != "" {
		cfg.Stateless = parseEnvBool(v)
	}
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_MEDIA_URI")); v != "" {
		cfg.MediaURI = v
	}
	if v, ok := os.LookupEnv("TYPEDOCK_MEDIA_BASE_URL"); ok {
		cfg.MediaBaseURL = strings.TrimSpace(v)
	}
	if v := strings.TrimSpace(os.Getenv("S3_AUTH")); v != "" {
		cfg.S3Auth = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv("S3_ENDPOINT")); v != "" {
		cfg.S3Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv("S3_REGION")); v != "" {
		cfg.S3Region = v
	}
	if v := os.Getenv("S3_ACCESS_KEY"); v != "" {
		cfg.S3AccessKey = v
	}
	if v := os.Getenv("S3_SECRET_KEY"); v != "" {
		cfg.S3SecretKey = v
	}
	if v := strings.TrimSpace(os.Getenv("S3_PATH_STYLE")); v != "" {
		cfg.S3PathStyle = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_WORK_DIR")); v != "" {
		cfg.WorkDir = v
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
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_REGISTRY_URL")); v != "" {
		cfg.RegistryURL = strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv("TYPEDOCK_REGISTRY_PUBLIC_KEYS")); v != "" {
		cfg.RegistryPublicKeys = splitCSVOrLines(v)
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

	if cfg.Stateless {
		if cfg.WorkDir == "" {
			cfg.WorkDir = filepath.Join(os.TempDir(), "typedock")
		} else if !filepath.IsAbs(cfg.WorkDir) {
			cfg.WorkDir = filepath.Join(cfg.RootDir, cfg.WorkDir)
		}
		if cfg.MediaBaseURL != "" {
			norm, err := NormalizeMediaBaseURL(cfg.MediaBaseURL, cfg.AppEnv)
			if err != nil {
				return nil, err
			}
			cfg.MediaBaseURL = norm
		}
	} else {
		if cfg.AppKey == "" || cfg.SessionSecret == "" {
			if err := loadOrPersistSecrets(cfg); err != nil {
				return nil, err
			}
		}
	}

	ConfigureTrustedProxies(cfg.TrustedProxies)

	return cfg, nil
}

// EffectiveWorkDir returns the ephemeral working directory for caches, temporary uploads,
// and extracted runtime bundles in stateless mode, or DataDir in traditional mode.
func (c *Config) EffectiveWorkDir() string {
	if c != nil && c.Stateless {
		if strings.TrimSpace(c.WorkDir) != "" {
			return c.WorkDir
		}
		return filepath.Join(os.TempDir(), "typedock")
	}
	if c == nil {
		return ""
	}
	return c.DataDir
}

// EnsureWorkDirs creates ephemeral working directories needed in stateless mode without
// touching the application root or public/uploads (supporting read-only root filesystems).
func (c *Config) EnsureWorkDirs() error {
	base := c.EffectiveWorkDir()
	dirs := []string{
		base,
		filepath.Join(base, "cache"),
		filepath.Join(base, "tmp"),
		filepath.Join(base, "themes"),
		filepath.Join(base, "plugins"),
		filepath.Join(base, "embeds"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// ValidateStateless verifies required settings before performing side effects in stateless mode.
// Error messages never include secret values.
func (c *Config) ValidateStateless(mode StatelessValidationMode) error {
	if c == nil || !c.Stateless {
		return nil
	}
	driver := strings.ToLower(strings.TrimSpace(c.DBDriver))
	if driver == "" || driver == "sqlite" || driver == "sqlite3" {
		return fmt.Errorf("stateless mode requires an external database driver (mysql, postgres, or libsql); sqlite is not supported")
	}
	if strings.TrimSpace(c.DBURL) != "" && strings.TrimSpace(c.DBSocket) != "" {
		return fmt.Errorf("DB_URL and DB_SOCKET cannot be used together")
	}
	if strings.TrimSpace(c.DBURL) == "" && strings.TrimSpace(c.DBSocket) == "" && strings.TrimSpace(c.DBHost) == "" {
		return fmt.Errorf("database connection settings (DB_URL, DB_SOCKET, or DB_HOST) are required in stateless mode")
	}
	if mode == StatelessValidateInitCLI {
		return nil
	}
	if strings.TrimSpace(c.AppKey) == "" {
		return fmt.Errorf("APP_KEY is required in stateless mode")
	}
	if strings.TrimSpace(c.SessionSecret) == "" {
		return fmt.Errorf("SESSION_SECRET is required in stateless mode")
	}
	scheme, _, _, err := ParseMediaURI(c.MediaURI)
	if err != nil {
		return err
	}
	authMode := strings.ToLower(strings.TrimSpace(c.S3Auth))
	if authMode == "" {
		if scheme == "gs" {
			authMode = "gcp-metadata"
		} else {
			authMode = "sigv4"
		}
	}
	switch authMode {
	case "sigv4":
		if strings.TrimSpace(c.S3AccessKey) == "" || strings.TrimSpace(c.S3SecretKey) == "" {
			return fmt.Errorf("S3_ACCESS_KEY and S3_SECRET_KEY are required when S3_AUTH=sigv4")
		}
	case "gcp-metadata":
		if scheme != "gs" {
			return fmt.Errorf("S3_AUTH=gcp-metadata requires a gs:// TYPEDOCK_MEDIA_URI")
		}
	case "aws-ecs":
		if scheme != "s3" {
			return fmt.Errorf("S3_AUTH=aws-ecs requires an s3:// TYPEDOCK_MEDIA_URI")
		}
	default:
		return fmt.Errorf("unsupported S3_AUTH %q (supported: sigv4, gcp-metadata, aws-ecs)", c.S3Auth)
	}
	if c.MediaBaseURL != "" {
		if _, err := NormalizeMediaBaseURL(c.MediaBaseURL, c.AppEnv); err != nil {
			return err
		}
	}
	return nil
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

// parseEnvBool accepts "1", "true", "yes", and "on" (case-insensitive) as true.
func parseEnvBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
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
// It never overwrites an unreadable or corrupted .secrets.json file, and uses
// exclusive creation so concurrent first-boot workers converge on the same keys.
func loadOrPersistSecrets(cfg *Config) error {
	if cfg.DataDir == "" {
		if cfg.AppKey == "" {
			cfg.AppKey = GenerateKey()
		}
		if cfg.SessionSecret == "" {
			cfg.SessionSecret = GenerateKey()
		}
		return nil
	}
	secPath := filepath.Join(cfg.DataDir, ".secrets.json")
	var stored persistedSecrets
	raw, err := os.ReadFile(secPath)
	fileExisted := false
	switch {
	case err == nil:
		fileExisted = true
		if len(bytes.TrimSpace(raw)) == 0 {
			return fmt.Errorf("secrets file %s is empty; restore it from backup or remove it intentionally before restarting", secPath)
		}
		if uErr := json.Unmarshal(raw, &stored); uErr != nil {
			return fmt.Errorf("cannot parse secrets file %s: %w (fix permissions or restore from backup; refusing to overwrite existing keys)", secPath, uErr)
		}
		if stored.AppKey == "" && stored.SessionSecret == "" {
			return fmt.Errorf("secrets file %s contains no keys; restore it from backup or remove it intentionally before restarting", secPath)
		}
	case os.IsNotExist(err):
		// First boot: will generate and create exclusively below.
	default:
		return fmt.Errorf("cannot read secrets file %s: %w (check file permissions; refusing to overwrite existing keys)", secPath, err)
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
	if !changed {
		return nil
	}

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir for secrets %s: %w", cfg.DataDir, err)
	}
	b, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal secrets: %w", err)
	}
	if fileExisted {
		// One key was already valid and the other was missing; persist atomically.
		if err := writeFileAtomic(secPath, b, 0o600); err != nil {
			return fmt.Errorf("persist secrets file %s: %w", secPath, err)
		}
		return nil
	}

	// Exclusive atomic creation so concurrent first-boot workers never diverge.
	created, err := createFileExclusiveAtomic(secPath, b, 0o600)
	if err != nil {
		return fmt.Errorf("create secrets file %s: %w", secPath, err)
	}
	if created {
		return nil
	}

	// Another worker won the race; reload the winning secrets file.
	winnerRaw, rErr := os.ReadFile(secPath)
	if rErr != nil {
		return fmt.Errorf("read secrets file created by peer worker %s: %w", secPath, rErr)
	}
	var winner persistedSecrets
	if uErr := json.Unmarshal(winnerRaw, &winner); uErr != nil {
		return fmt.Errorf("parse secrets file created by peer worker %s: %w", secPath, uErr)
	}
	if winner.AppKey == "" || winner.SessionSecret == "" {
		return fmt.Errorf("secrets file %s created by peer worker is incomplete", secPath)
	}
	cfg.AppKey = winner.AppKey
	cfg.SessionSecret = winner.SessionSecret
	return nil
}

// createFileExclusiveAtomic writes data to a private temp file and links it to path
// without overwriting an existing file. Returns (true, nil) if this call created path,
// or (false, nil) if another process created path first.
func createFileExclusiveAtomic(path string, data []byte, perm os.FileMode) (bool, error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".secrets-tmp-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	defer func() {
		if rmErr := os.Remove(tmp); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Debug("remove temp secrets file failed", "path", tmp, "err", rmErr)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return false, errors.Join(err, f.Close())
	}
	if _, err := f.Write(data); err != nil {
		return false, errors.Join(err, f.Close())
	}
	if err := f.Sync(); err != nil {
		return false, errors.Join(err, f.Close())
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Link(tmp, path); err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		// Fallback for filesystems that do not support hard links.
		ef, oErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if oErr != nil {
			if os.IsExist(oErr) {
				return false, nil
			}
			return false, oErr
		}
		_, wErr := ef.Write(data)
		sErr := ef.Sync()
		cErr := ef.Close()
		if err := errors.Join(wErr, sErr, cErr); err != nil {
			return false, err
		}
		return true, nil
	}
	return true, nil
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
