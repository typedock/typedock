package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func TestResolveRuntimeModeRules(t *testing.T) {
	valid := []struct {
		name string
		env  map[string]string
		want RuntimeMode
	}{
		{"unset defaults to standard", map[string]string{}, ModeStandard},
		{"explicit standard", map[string]string{"TYPEDOCK_MODE": "standard"}, ModeStandard},
		{"explicit managed", map[string]string{"TYPEDOCK_MODE": "managed"}, ModeManaged},
		{"explicit stateless", map[string]string{"TYPEDOCK_MODE": "stateless"}, ModeStateless},
		{"whitespace trimmed managed", map[string]string{"TYPEDOCK_MODE": "  managed \t"}, ModeManaged},
		{"whitespace trimmed stateless", map[string]string{"TYPEDOCK_MODE": " stateless\n"}, ModeStateless},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveRuntimeMode(mapLookup(tc.env))
			if err != nil {
				t.Fatalf("ResolveRuntimeMode(%v) unexpected error: %v", tc.env, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveRuntimeMode(%v) = %q, want %q", tc.env, got, tc.want)
			}
		})
	}

	invalid := []struct {
		name        string
		env         map[string]string
		wantContain string
	}{
		{"explicit empty", map[string]string{"TYPEDOCK_MODE": ""}, "standard, managed, stateless"},
		{"whitespace only", map[string]string{"TYPEDOCK_MODE": "   "}, "standard, managed, stateless"},
		{"unknown value", map[string]string{"TYPEDOCK_MODE": "docker"}, "standard, managed, stateless"},
		{"boolean true", map[string]string{"TYPEDOCK_MODE": "true"}, "standard, managed, stateless"},
		{"boolean false", map[string]string{"TYPEDOCK_MODE": "false"}, "standard, managed, stateless"},
		{"uppercase STANDARD", map[string]string{"TYPEDOCK_MODE": "STANDARD"}, "standard, managed, stateless"},
		{"mixed case Managed", map[string]string{"TYPEDOCK_MODE": "Managed"}, "standard, managed, stateless"},
		{"uppercase STATELESS", map[string]string{"TYPEDOCK_MODE": "STATELESS"}, "standard, managed, stateless"},
		{"legacy true", map[string]string{"TYPEDOCK_STATELESS": "true"}, "TYPEDOCK_MODE=stateless"},
		{"legacy false", map[string]string{"TYPEDOCK_STATELESS": "false"}, "unset TYPEDOCK_STATELESS"},
		{"legacy empty", map[string]string{"TYPEDOCK_STATELESS": ""}, "unset TYPEDOCK_STATELESS"},
		{"legacy and new both set (true)", map[string]string{"TYPEDOCK_STATELESS": "true", "TYPEDOCK_MODE": "stateless"}, "cannot be combined"},
		{"legacy and new both set (false)", map[string]string{"TYPEDOCK_STATELESS": "false", "TYPEDOCK_MODE": "standard"}, "cannot be combined"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveRuntimeMode(mapLookup(tc.env))
			if err == nil {
				t.Fatalf("ResolveRuntimeMode(%v) = %q, want error containing %q", tc.env, got, tc.wantContain)
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantContain)
			}
		})
	}
}

func TestRuntimeModeCapabilityMatrix(t *testing.T) {
	std := &Config{Mode: ModeStandard}
	mng := &Config{Mode: ModeManaged}
	stl := &Config{Mode: ModeStateless}

	check := func(name string, got, want bool) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}

	// standard
	check("std.UsesObjectMedia", std.UsesObjectMedia(), false)
	check("std.UsesPackageStore", std.UsesPackageStore(), false)
	check("std.UsesSeparateWorkDir", std.UsesSeparateWorkDir(), false)
	check("std.UsesEphemeralDataDir", std.UsesEphemeralDataDir(), false)
	check("std.RequiresExternalDB", std.RequiresExternalDB(), false)
	check("std.AllowsSelfUpdate", std.AllowsSelfUpdate(), true)
	check("std.AllowsLocalBackup", std.AllowsLocalBackup(), true)
	check("std.AllowsWebInstaller", std.AllowsWebInstaller(), true)
	check("std.AllowsFileRecovery", std.AllowsFileRecovery(), true)
	check("std.AllowsFastCGICGI", std.AllowsFastCGICGI(), true)
	check("std.RunsWebJobs(false)", std.RunsWebJobs(false), true)
	check("std.RunsWebJobs(true)", std.RunsWebJobs(true), false)

	// managed
	check("mng.UsesObjectMedia", mng.UsesObjectMedia(), true)
	check("mng.UsesPackageStore", mng.UsesPackageStore(), true)
	check("mng.UsesSeparateWorkDir", mng.UsesSeparateWorkDir(), true)
	check("mng.UsesEphemeralDataDir", mng.UsesEphemeralDataDir(), false)
	check("mng.RequiresExternalDB", mng.RequiresExternalDB(), false)
	check("mng.AllowsSelfUpdate", mng.AllowsSelfUpdate(), false)
	check("mng.AllowsLocalBackup", mng.AllowsLocalBackup(), false)
	check("mng.AllowsWebInstaller", mng.AllowsWebInstaller(), false)
	check("mng.AllowsFileRecovery", mng.AllowsFileRecovery(), false)
	check("mng.AllowsFastCGICGI", mng.AllowsFastCGICGI(), false)
	check("mng.RunsWebJobs(false)", mng.RunsWebJobs(false), true)
	check("mng.RunsWebJobs(true)", mng.RunsWebJobs(true), false)

	// stateless
	check("stl.UsesObjectMedia", stl.UsesObjectMedia(), true)
	check("stl.UsesPackageStore", stl.UsesPackageStore(), true)
	check("stl.UsesSeparateWorkDir", stl.UsesSeparateWorkDir(), true)
	check("stl.UsesEphemeralDataDir", stl.UsesEphemeralDataDir(), true)
	check("stl.RequiresExternalDB", stl.RequiresExternalDB(), true)
	check("stl.AllowsSelfUpdate", stl.AllowsSelfUpdate(), false)
	check("stl.AllowsLocalBackup", stl.AllowsLocalBackup(), false)
	check("stl.AllowsWebInstaller", stl.AllowsWebInstaller(), false)
	check("stl.AllowsFileRecovery", stl.AllowsFileRecovery(), false)
	check("stl.AllowsFastCGICGI", stl.AllowsFastCGICGI(), false)
	check("stl.RunsWebJobs(false)", stl.RunsWebJobs(false), false)
	check("stl.RunsWebJobs(true)", stl.RunsWebJobs(true), false)
}

func TestLegacyStatelessJSONRejectedWithoutSideEffects(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tier2       bool
		jsonBody    string
		wantContain string
	}{
		{"root config stateless true", false, `{"stateless": true, "app_url": "https://example.com"}`, "TYPEDOCK_MODE=stateless"},
		{"root config stateless false", false, `{"stateless": false, "app_url": "https://example.com"}`, "TYPEDOCK_MODE=standard"},
		{"data config stateless false", true, `{"stateless": false}`, "TYPEDOCK_MODE=standard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "storage")
			target := filepath.Join(root, "config.json")
			if tc.tier2 {
				if err := os.MkdirAll(dataDir, 0o700); err != nil {
					t.Fatal(err)
				}
				target = filepath.Join(dataDir, "config.json")
			}
			if err := os.WriteFile(target, []byte(tc.jsonBody), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := LoadConfig(root, "")
			if err == nil || !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("LoadConfig error = %v, want containing %q", err, tc.wantContain)
			}

			// File must not be modified.
			after, rErr := os.ReadFile(target)
			if rErr != nil {
				t.Fatalf("read config after rejection: %v", rErr)
			}
			if string(after) != tc.jsonBody {
				t.Fatalf("config file was modified: got %q, want %q", string(after), tc.jsonBody)
			}
			// Secrets file must not be generated on error.
			if _, sErr := os.Stat(filepath.Join(dataDir, ".secrets.json")); !os.IsNotExist(sErr) {
				t.Fatalf(".secrets.json should not be created on config rejection")
			}
		})
	}
}

func TestManagedConfigValidationAndNoAutoSecrets(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "persistent")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TYPEDOCK_MODE", "managed")
	t.Setenv("TYPEDOCK_DATA_DIR", dataDir)
	t.Setenv("TYPEDOCK_WORK_DIR", workDir)
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("APP_KEY", "")
	t.Setenv("SESSION_SECRET", "")
	t.Setenv("TYPEDOCK_MEDIA_URI", "s3://example-private/")
	t.Setenv("S3_AUTH", "sigv4")
	t.Setenv("S3_ENDPOINT", "https://acct.r2.cloudflarestorage.com")
	t.Setenv("S3_REGION", "auto")
	t.Setenv("S3_ACCESS_KEY", "ak-test")
	t.Setenv("S3_SECRET_KEY", "sk-test")

	cfg, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.IsManaged() {
		t.Fatalf("expected ModeManaged, got %q", cfg.Mode)
	}
	if cfg.AppKey != "" || cfg.SessionSecret != "" {
		t.Fatal("managed mode must not auto-generate APP_KEY or SESSION_SECRET")
	}
	if _, sErr := os.Stat(filepath.Join(dataDir, ".secrets.json")); !os.IsNotExist(sErr) {
		t.Fatal("managed mode must not persist .secrets.json")
	}
	if cfg.EffectiveWorkDir() != workDir {
		t.Fatalf("EffectiveWorkDir = %q, want %q", cfg.EffectiveWorkDir(), workDir)
	}
	if cfg.DBSQLitePath != filepath.Join(dataDir, "cms.db") {
		t.Fatalf("default managed SQLite path = %q, want %q", cfg.DBSQLitePath, filepath.Join(dataDir, "cms.db"))
	}

	// InitCLI (migrate/seed) passes without APP_KEY/SESSION_SECRET.
	if err := cfg.ValidateRuntime(RuntimeValidateInitCLI); err != nil {
		t.Fatalf("ValidateRuntime(InitCLI) unexpected error: %v", err)
	}
	// Web fails when APP_KEY/SESSION_SECRET are missing.
	if err := cfg.ValidateRuntime(RuntimeValidateWeb); err == nil || !strings.Contains(err.Error(), "APP_KEY") {
		t.Fatalf("expected APP_KEY error, got %v", err)
	}

	cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
	cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
	if err := cfg.ValidateRuntime(RuntimeValidateWeb); err != nil {
		t.Fatalf("expected valid managed SQLite config, got: %v", err)
	}

	// Explicit TYPEDOCK_DATA_DIR required for Web.
	noExplicit := *cfg
	noExplicit.DataDirExplicit = false
	if err := noExplicit.ValidateRuntime(RuntimeValidateWeb); err == nil || !strings.Contains(err.Error(), "TYPEDOCK_DATA_DIR") {
		t.Fatalf("expected explicit TYPEDOCK_DATA_DIR error, got %v", err)
	}

	// In-memory SQLite rejected.
	memCfg := *cfg
	memCfg.DBSQLitePath = ":memory:"
	if err := memCfg.ValidateRuntime(RuntimeValidateWeb); err == nil {
		t.Fatal("expected :memory: SQLite to be rejected in managed mode")
	}

	// SQLite inside WorkDir rejected.
	workDBCfg := *cfg
	workDBCfg.DBSQLitePath = filepath.Join(workDir, "cms.db")
	if err := workDBCfg.ValidateRuntime(RuntimeValidateWeb); err == nil {
		t.Fatal("expected SQLite inside WorkDir to be rejected in managed mode")
	}

	// SQLite outside DataDir (e.g., ephemeral /tmp/cms.db) rejected.
	outsideDBCfg := *cfg
	outsideDBCfg.DBSQLitePath = filepath.Join(tmp, "ephemeral.db")
	if err := outsideDBCfg.ValidateRuntime(RuntimeValidateWeb); err == nil || !strings.Contains(err.Error(), "must reside inside TYPEDOCK_DATA_DIR") {
		t.Fatalf("expected SQLite outside TYPEDOCK_DATA_DIR to be rejected, got %v", err)
	}

	// Overlapping DataDir and WorkDir rejected (lexical and via symlink).
	overlapCfg := *cfg
	overlapCfg.WorkDir = filepath.Join(dataDir, "tmp")
	if err := overlapCfg.ValidateRuntime(RuntimeValidateWeb); err == nil {
		t.Fatal("expected overlapping DataDir/WorkDir to be rejected in managed mode")
	}
	symLinkWork := filepath.Join(tmp, "work-link")
	if err := os.Symlink(dataDir, symLinkWork); err == nil {
		symCfg := *cfg
		symCfg.WorkDir = symLinkWork
		if err := symCfg.ValidateRuntime(RuntimeValidateWeb); err == nil {
			t.Fatal("expected symlink-overlapping DataDir/WorkDir to be rejected in managed mode")
		}
	}

	// Unwritable DataDir (regular file blocking directory creation) rejected.
	blockingFile := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badDataCfg := *cfg
	badDataCfg.DataDir = blockingFile
	badDataCfg.DBSQLitePath = filepath.Join(blockingFile, "cms.db")
	if err := badDataCfg.ValidateRuntime(RuntimeValidateWeb); err == nil {
		t.Fatal("expected unwritable DataDir to be rejected in managed mode")
	}

	// All supported external DB driver aliases (including turso) work in both managed and stateless modes.
	for _, driver := range []string{"mysql", "postgres", "postgresql", "pgsql", "libsql", "turso"} {
		for _, mode := range []RuntimeMode{ModeManaged, ModeStateless} {
			extCfg := *cfg
			extCfg.Mode = mode
			extCfg.DBDriver = driver
			extCfg.DBURL = ""
			extCfg.DBSocket = ""
			if driver == "libsql" || driver == "turso" {
				extCfg.DBURL = "libsql://example.turso.io"
			} else {
				extCfg.DBHost = "127.0.0.1"
				extCfg.DBDatabase = "typedock"
			}
			if err := extCfg.ValidateRuntime(RuntimeValidateWeb); err != nil {
				t.Errorf("mode=%s driver=%s expected valid config, got: %v", mode, driver, err)
			}
		}
	}

	// Stateless still rejects SQLite.
	stlCfg := *cfg
	stlCfg.Mode = ModeStateless
	stlCfg.DBDriver = "sqlite"
	if err := stlCfg.ValidateRuntime(RuntimeValidateWeb); err == nil || !strings.Contains(err.Error(), "sqlite is not supported") {
		t.Fatalf("expected stateless SQLite rejection, got %v", err)
	}
}
