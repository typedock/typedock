package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RuntimeMode selects how TypeDock persists data, manages media/packages, and runs background jobs.
type RuntimeMode string

const (
	// ModeStandard is the traditional deployment mode (shared hosting, VPS, local disk / plugins).
	ModeStandard RuntimeMode = "standard"
	// ModeManaged is the persistent-volume container mode (SQLite or external DB + object storage + pkgstore + web jobs).
	ModeManaged RuntimeMode = "managed"
	// ModeStateless is the ephemeral container mode (external DB required + object storage + pkgstore + external queue-work).
	ModeStateless RuntimeMode = "stateless"
)

// RuntimeValidationMode controls which settings are required when validating managed or stateless configuration.
type RuntimeValidationMode int

const (
	// RuntimeValidateWeb validates full web runtime requirements (DB, dirs, secrets, object storage, media base URL).
	RuntimeValidateWeb RuntimeValidationMode = iota
	// RuntimeValidateInitCLI validates minimal requirements for init-only CLI commands (migrate, seed).
	RuntimeValidateInitCLI
	// RuntimeValidateWorkerCLI validates requirements for worker/state/package CLI commands (queue-work, packages, apply, etc.).
	RuntimeValidateWorkerCLI
)

// ResolveRuntimeMode resolves RuntimeMode purely from environment variables without any
// filesystem, secret generation, database, or network side effects.
//
// Rules:
//   - If legacy TYPEDOCK_STATELESS is present (any value, including "false" or ""), return a migration error.
//   - If TYPEDOCK_MODE is unset, return ModeStandard.
//   - If TYPEDOCK_MODE is set, trim leading/trailing whitespace and require an exact lowercase match
//     against "standard", "managed", or "stateless".
func ResolveRuntimeMode(lookup func(string) (string, bool)) (RuntimeMode, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	legacyVal, hasLegacy := lookup("TYPEDOCK_STATELESS")
	rawMode, hasMode := lookup("TYPEDOCK_MODE")
	if hasLegacy {
		trimmedLegacy := strings.TrimSpace(legacyVal)
		guidance := "unset TYPEDOCK_STATELESS (leave TYPEDOCK_MODE unset or set TYPEDOCK_MODE=standard)"
		if parseEnvBool(trimmedLegacy) {
			guidance = "unset TYPEDOCK_STATELESS and set TYPEDOCK_MODE=stateless"
		}
		if hasMode {
			return "", fmt.Errorf("legacy TYPEDOCK_STATELESS cannot be combined with TYPEDOCK_MODE; %s", guidance)
		}
		return "", fmt.Errorf("TYPEDOCK_STATELESS has been replaced by TYPEDOCK_MODE; %s", guidance)
	}
	if !hasMode {
		return ModeStandard, nil
	}
	trimmed := strings.TrimSpace(rawMode)
	switch RuntimeMode(trimmed) {
	case ModeStandard, ModeManaged, ModeStateless:
		return RuntimeMode(trimmed), nil
	default:
		return "", fmt.Errorf("invalid TYPEDOCK_MODE %q (allowed values: standard, managed, stateless)", rawMode)
	}
}

// AllowsFastCGICGI reports whether the given mode supports FastCGI / CGI entrypoints.
func (m RuntimeMode) AllowsFastCGICGI() bool {
	return m == "" || m == ModeStandard
}

// checkLegacyStatelessJSONKey rejects legacy config.json files that still contain the "stateless" key
// without modifying the file on disk.
func checkLegacyStatelessJSONKey(raw []byte, path string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil // caller's json.Unmarshal will report syntax error
	}
	valRaw, exists := fields["stateless"]
	if !exists {
		return nil
	}
	var b bool
	if err := json.Unmarshal(valRaw, &b); err == nil {
		if b {
			return fmt.Errorf("legacy \"stateless\": true found in %s; remove the \"stateless\" key from that file and set environment variable TYPEDOCK_MODE=stateless", path)
		}
		return fmt.Errorf("legacy \"stateless\": false found in %s; remove the \"stateless\" key from that file (leave TYPEDOCK_MODE unset or set TYPEDOCK_MODE=standard)", path)
	}
	return fmt.Errorf("legacy \"stateless\" key found in %s; remove it from that file and select the mode via TYPEDOCK_MODE (standard, managed, stateless)", path)
}

// EffectiveMode returns the resolved runtime mode, defaulting to ModeStandard if unset.
func (c *Config) EffectiveMode() RuntimeMode {
	if c == nil || c.Mode == "" {
		return ModeStandard
	}
	return c.Mode
}

// IsStandard reports whether TypeDock is running in standard mode.
func (c *Config) IsStandard() bool { return c.EffectiveMode() == ModeStandard }

// IsManaged reports whether TypeDock is running in managed mode.
func (c *Config) IsManaged() bool { return c.EffectiveMode() == ModeManaged }

// IsStateless reports whether TypeDock is running in stateless mode.
func (c *Config) IsStateless() bool { return c.EffectiveMode() == ModeStateless }

// UsesObjectMedia reports whether media uploads and delivery use environment-managed object storage.
func (c *Config) UsesObjectMedia() bool { return c.IsManaged() || c.IsStateless() }

// UsesPackageStore reports whether themes, plugins, and embeds use pkgstore overlays on top of bundled assets.
func (c *Config) UsesPackageStore() bool { return c.IsManaged() || c.IsStateless() }

// UsesSeparateWorkDir reports whether ephemeral caches, temp uploads, and extracted runtime bundles
// live in WorkDir separate from DataDir.
func (c *Config) UsesSeparateWorkDir() bool { return c.IsManaged() || c.IsStateless() }

// UsesEphemeralDataDir reports whether no persistent local DataDir is expected (stateless only).
func (c *Config) UsesEphemeralDataDir() bool { return c.IsStateless() }

// RequiresExternalDB reports whether an external database (mysql, postgres, libsql) is mandatory.
func (c *Config) RequiresExternalDB() bool { return c.IsStateless() }

// AllowsSelfUpdate reports whether in-place binary self-update and rollback are enabled.
func (c *Config) AllowsSelfUpdate() bool { return c.IsStandard() }

// AllowsLocalBackup reports whether built-in Backup & Export, -cli backup, and installer backup restore are enabled.
func (c *Config) AllowsLocalBackup() bool { return c.IsStandard() }

// AllowsWebInstaller reports whether the interactive web installer is enabled.
func (c *Config) AllowsWebInstaller() bool { return c.IsStandard() }

// AllowsFileRecovery reports whether file-based .recovery password reset is enabled.
func (c *Config) AllowsFileRecovery() bool { return c.IsStandard() }

// AllowsFastCGICGI reports whether FastCGI and CGI entrypoints are supported.
func (c *Config) AllowsFastCGICGI() bool { return c.IsStandard() }

// RunsStartupInit reports whether web startup automatically runs migrations and env bootstrap.
func (c *Config) RunsStartupInit() bool { return !c.IsStateless() && !c.SkipStartupInit }

// RunsWebJobs reports whether the HTTP server runs in-process queue ticker / piggyback jobs,
// honoring entrypoint-specific disable flags (e.g. CGI).
func (c *Config) RunsWebJobs(disablePiggyback bool) bool {
	if c.IsStateless() {
		return false
	}
	return !disablePiggyback
}

// UsesDBPingRetry reports whether external DB connections should retry initial ping on startup.
func (c *Config) UsesDBPingRetry() bool { return c.IsManaged() || c.IsStateless() }

// RequiresExplicitSeedPassword reports whether `-cli seed` must not auto-generate a password to stdout.
func (c *Config) RequiresExplicitSeedPassword() bool { return c.IsManaged() || c.IsStateless() }

// ValidateRuntime verifies required settings for the active RuntimeMode before performing side effects.
// Error messages never include secret values.
func (c *Config) ValidateRuntime(scope RuntimeValidationMode) error {
	if c == nil || c.IsStandard() {
		return nil
	}
	switch c.EffectiveMode() {
	case ModeStateless:
		return c.validateStatelessRuntime(scope)
	case ModeManaged:
		return c.validateManagedRuntime(scope)
	default:
		return fmt.Errorf("unsupported runtime mode %q", c.Mode)
	}
}

func (c *Config) validateStatelessRuntime(scope RuntimeValidationMode) error {
	driver := strings.ToLower(strings.TrimSpace(c.DBDriver))
	if driver == "" || driver == "sqlite" || driver == "sqlite3" {
		return fmt.Errorf("stateless mode requires an external database driver (mysql, postgres, or libsql); sqlite is not supported")
	}
	if err := c.validateExternalDBFields(driver, "stateless"); err != nil {
		return err
	}
	if scope == RuntimeValidateInitCLI {
		return nil
	}
	return c.validateSharedContainerRequirements("stateless")
}

func (c *Config) validateManagedRuntime(scope RuntimeValidationMode) error {
	if scope == RuntimeValidateWeb && !c.DataDirExplicit {
		return fmt.Errorf("TYPEDOCK_DATA_DIR must be explicitly set to a persistent directory in managed mode")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("TYPEDOCK_DATA_DIR must not be empty in managed mode")
	}
	workDir := c.EffectiveWorkDir()
	if pathsOverlap(c.DataDir, workDir) {
		return fmt.Errorf("TYPEDOCK_DATA_DIR (%s) and TYPEDOCK_WORK_DIR (%s) must be separate non-overlapping directories in managed mode", c.DataDir, workDir)
	}
	driver := strings.ToLower(strings.TrimSpace(c.DBDriver))
	switch driver {
	case "", "sqlite", "sqlite3":
		if isSQLiteMemoryPath(c.DBSQLitePath) {
			return fmt.Errorf("in-memory SQLite database (%q) is not allowed in managed mode; store the database on persistent TYPEDOCK_DATA_DIR", c.DBSQLitePath)
		}
		dbPath := cleanSQLiteFilePath(c.DBSQLitePath)
		if !isSubPath(c.DataDir, dbPath) {
			return fmt.Errorf("SQLite database path (%s) must reside inside TYPEDOCK_DATA_DIR (%s) in managed mode", c.DBSQLitePath, c.DataDir)
		}
		if isSubPath(workDir, dbPath) {
			return fmt.Errorf("SQLite database path (%s) must not reside inside TYPEDOCK_WORK_DIR (%s) in managed mode", c.DBSQLitePath, workDir)
		}
		if !CheckDirWritable(c.DataDir) {
			return fmt.Errorf("TYPEDOCK_DATA_DIR (%s) is not writable in managed mode", c.DataDir)
		}
		dbDir := filepath.Dir(dbPath)
		if !CheckDirWritable(dbDir) {
			return fmt.Errorf("SQLite database directory (%s) is not writable in managed mode", dbDir)
		}
	case "mysql", "postgres", "postgresql", "pgsql", "libsql", "turso":
		if err := c.validateExternalDBFields(driver, "managed"); err != nil {
			return err
		}
		if scope == RuntimeValidateWeb && !CheckDirWritable(c.DataDir) {
			return fmt.Errorf("TYPEDOCK_DATA_DIR (%s) is not writable in managed mode", c.DataDir)
		}
	default:
		return fmt.Errorf("unsupported DB_DRIVER %q in managed mode (supported: sqlite, mysql, postgres, libsql, turso)", c.DBDriver)
	}
	if scope == RuntimeValidateInitCLI {
		return nil
	}
	return c.validateSharedContainerRequirements("managed")
}

func (c *Config) validateExternalDBFields(driver, modeName string) error {
	switch driver {
	case "mysql", "postgres", "postgresql", "pgsql", "libsql", "turso":
	default:
		return fmt.Errorf("unsupported DB_DRIVER %q in %s mode (supported: mysql, postgres, libsql, turso)", c.DBDriver, modeName)
	}
	if strings.TrimSpace(c.DBURL) != "" && strings.TrimSpace(c.DBSocket) != "" {
		return fmt.Errorf("DB_URL and DB_SOCKET cannot be used together")
	}
	if strings.TrimSpace(c.DBURL) == "" && strings.TrimSpace(c.DBSocket) == "" && strings.TrimSpace(c.DBHost) == "" {
		return fmt.Errorf("database connection settings (DB_URL, DB_SOCKET, or DB_HOST) are required in %s mode", modeName)
	}
	return nil
}

func (c *Config) validateSharedContainerRequirements(modeName string) error {
	if strings.TrimSpace(c.AppKey) == "" {
		return fmt.Errorf("APP_KEY is required in %s mode", modeName)
	}
	if strings.TrimSpace(c.SessionSecret) == "" {
		return fmt.Errorf("SESSION_SECRET is required in %s mode", modeName)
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

func isSQLiteMemoryPath(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return false
	}
	if s == ":memory:" || strings.HasPrefix(s, "file::memory:") {
		return true
	}
	return strings.Contains(s, "mode=memory")
}

func cleanSQLiteFilePath(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "file:") {
		s = strings.TrimPrefix(s, "file:")
		if idx := strings.IndexByte(s, '?'); idx >= 0 {
			s = s[:idx]
		}
	}
	return s
}

// resolveRealPath resolves symlinks on the deepest existing ancestor of p so containment
// and overlap checks hold even when symlinks exist or leaf directories have not been created yet.
func resolveRealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
	}
}

func isSubPath(parent, child string) bool {
	if strings.TrimSpace(parent) == "" || strings.TrimSpace(child) == "" {
		return false
	}
	absParent := resolveRealPath(parent)
	absChild := resolveRealPath(child)
	rel, err := filepath.Rel(absParent, absChild)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathsOverlap(a, b string) bool {
	return isSubPath(a, b) || isSubPath(b, a)
}
