package core

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestLoadConfigRefusesToOverwriteCorruptOrEmptySecretsFile(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"empty", ""},
		{"truncated", `{"app_key":"abc`},
		{"empty_object", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "storage")
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			secPath := filepath.Join(dataDir, ".secrets.json")
			if err := os.WriteFile(secPath, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write secrets: %v", err)
			}

			if _, err := LoadConfig(root, dataDir); err == nil {
				t.Fatalf("expected LoadConfig to fail on %s secrets file", tc.name)
			}

			got, err := os.ReadFile(secPath)
			if err != nil {
				t.Fatalf("read secrets after failed load: %v", err)
			}
			if string(got) != tc.content {
				t.Fatalf("secrets file was overwritten: got %q, want %q", string(got), tc.content)
			}
		})
	}
}

func TestLoadConfigConcurrentFirstBootSharesSingleSecretsFile(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "storage")

	const workers = 20
	appKeys := make([]string, workers)
	sessSecrets := make([]string, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cfg, err := LoadConfig(root, dataDir)
			if err != nil {
				errs[idx] = err
				return
			}
			appKeys[idx] = cfg.AppKey
			sessSecrets[idx] = cfg.SessionSecret
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if appKeys[i] == "" || sessSecrets[i] == "" {
			t.Fatalf("worker %d got empty key", i)
		}
		if appKeys[i] != appKeys[0] || sessSecrets[i] != sessSecrets[0] {
			t.Fatalf("worker %d diverged: got (%q, %q), want (%q, %q)", i, appKeys[i], sessSecrets[i], appKeys[0], sessSecrets[0])
		}
	}
}

func TestLoadConfigDriverDefaultPortAndBoolParsing(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "storage")

	t.Setenv("DB_DRIVER", "postgres")
	t.Setenv("DB_PORT", "")
	t.Setenv("APP_DEBUG", "on")
	cfg, err := LoadConfig(root, dataDir)
	if err != nil {
		t.Fatalf("LoadConfig postgres: %v", err)
	}
	if cfg.DBPort != 5432 {
		t.Fatalf("postgres default DBPort = %d, want 5432", cfg.DBPort)
	}
	if !cfg.AppDebug {
		t.Fatalf("APP_DEBUG=on was not parsed as true")
	}

	t.Setenv("DB_DRIVER", "mysql")
	t.Setenv("APP_DEBUG", "yes")
	cfgMySQL, err := LoadConfig(root, dataDir)
	if err != nil {
		t.Fatalf("LoadConfig mysql: %v", err)
	}
	if cfgMySQL.DBPort != 3306 {
		t.Fatalf("mysql default DBPort = %d, want 3306", cfgMySQL.DBPort)
	}
	if !cfgMySQL.AppDebug {
		t.Fatalf("APP_DEBUG=yes was not parsed as true")
	}
}
