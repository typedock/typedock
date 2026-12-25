package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseMediaURI(t *testing.T) {
	tests := []struct {
		raw        string
		wantScheme string
		wantBucket string
		wantPrefix string
		wantErr    bool
	}{
		{"gs://my-bucket/site-a/", "gs", "my-bucket", "site-a", false},
		{"gs://my-bucket", "gs", "my-bucket", "", false},
		{"s3://prod-media/blog/v1/", "s3", "prod-media", "blog/v1", false},
		{"", "", "", "", true},
		{"https://example.com/bucket", "", "", "", true},
		{"gs://my-bucket/../escape", "", "", "", true},
		{"s3://user:pass@bucket/prefix", "", "", "", true},
		{"gs://my-bucket/site?query=1", "", "", "", true},
	}
	for _, tc := range tests {
		scheme, bucket, prefix, err := ParseMediaURI(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMediaURI(%q) expected error, got nil", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMediaURI(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if scheme != tc.wantScheme || bucket != tc.wantBucket || prefix != tc.wantPrefix {
			t.Errorf("ParseMediaURI(%q) = (%q,%q,%q), want (%q,%q,%q)",
				tc.raw, scheme, bucket, prefix, tc.wantScheme, tc.wantBucket, tc.wantPrefix)
		}
	}
}

func TestNormalizeMediaBaseURL(t *testing.T) {
	got, err := NormalizeMediaBaseURL("https://cdn.example.com/site-a/", "production")
	if err != nil || got != "https://cdn.example.com/site-a" {
		t.Fatalf("NormalizeMediaBaseURL valid = (%q, %v)", got, err)
	}
	if _, err := NormalizeMediaBaseURL("http://cdn.example.com", "production"); err == nil {
		t.Fatal("expected http to be rejected in production")
	}
	if gotDev, err := NormalizeMediaBaseURL("http://localhost:9000/cdn/", "development"); err != nil || gotDev != "http://localhost:9000/cdn" {
		t.Fatalf("expected http allowed in development, got (%q, %v)", gotDev, err)
	}
	for _, bad := range []string{
		"https://user:pass@cdn.example.com",
		"https://cdn.example.com?foo=bar",
		"https://cdn.example.com#frag",
		"ftp://cdn.example.com",
	} {
		if _, err := NormalizeMediaBaseURL(bad, "production"); err == nil {
			t.Errorf("expected %q to be rejected", bad)
		}
	}
}

func TestMediaPublicURLAndAbsolute(t *testing.T) {
	if got := MediaPublicURL("", "/blog", "/uploads/2026/12/a.webp"); got != "/blog/uploads/2026/12/a.webp" {
		t.Errorf("without CDN with basePath: got %q", got)
	}
	if got := MediaPublicURL("https://cdn.example.com/site-a/", "/blog", "/uploads/2026/12/a.webp"); got != "https://cdn.example.com/site-a/uploads/2026/12/a.webp" {
		t.Errorf("with CDN (must not duplicate basePath): got %q", got)
	}
	if got := AbsolutePublicURL("https://www.example.com/blog", "", "/blog", "/uploads/a.webp"); got != "https://www.example.com/blog/uploads/a.webp" {
		t.Errorf("AbsolutePublicURL without CDN: got %q", got)
	}
	if got := AbsolutePublicURL("https://www.example.com/blog", "https://cdn.example.com/site-a", "/blog", "/uploads/a.webp"); got != "https://cdn.example.com/site-a/uploads/a.webp" {
		t.Errorf("AbsolutePublicURL with CDN: got %q", got)
	}
}

func TestStatelessConfigValidationAndNoAutoSecrets(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TYPEDOCK_STATELESS", "true")
	t.Setenv("DB_DRIVER", "mysql")
	t.Setenv("DB_SOCKET", "/cloudsql/proj:region:inst")
	t.Setenv("DB_URL", "")
	t.Setenv("APP_KEY", "")
	t.Setenv("SESSION_SECRET", "")
	t.Setenv("TYPEDOCK_MEDIA_URI", "gs://my-private/site-a/")
	t.Setenv("S3_AUTH", "gcp-metadata")

	cfg, err := LoadConfig(tmp, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Stateless {
		t.Fatal("expected cfg.Stateless = true")
	}
	if cfg.AppKey != "" || cfg.SessionSecret != "" {
		t.Fatal("stateless mode must not auto-generate APP_KEY or SESSION_SECRET")
	}
	if _, statErr := os.Stat(filepath.Join(cfg.DataDir, ".secrets.json")); !os.IsNotExist(statErr) {
		t.Fatal("stateless mode must not persist .secrets.json")
	}
	if err := cfg.ValidateStateless(StatelessValidateInitCLI); err != nil {
		t.Fatalf("ValidateStateless(InitCLI) should pass without APP_KEY/SESSION_SECRET: %v", err)
	}
	if err := cfg.ValidateStateless(StatelessValidateWeb); err == nil {
		t.Fatal("ValidateStateless(Web) should fail when APP_KEY is missing")
	}

	// Valid full stateless config for ECS + S3
	cfg.AppKey = "base64:0123456789abcdef0123456789abcdef"
	cfg.SessionSecret = "base64:fedcba9876543210fedcba9876543210"
	cfg.MediaURI = "s3://prod-bucket/site-b/"
	cfg.S3Auth = "aws-ecs"
	if err := cfg.ValidateStateless(StatelessValidateWeb); err != nil {
		t.Fatalf("expected valid aws-ecs stateless config, got: %v", err)
	}

	// DB_URL + DB_SOCKET conflict must be rejected
	cfg.DBURL = "user:pass@tcp(127.0.0.1:3306)/db"
	if err := cfg.ValidateStateless(StatelessValidateWeb); err == nil {
		t.Fatal("expected DB_URL + DB_SOCKET conflict error")
	}
}

func TestPostgresDriverAliasesDefaultToPort5432(t *testing.T) {
	for _, driver := range []string{"postgres", "postgresql", "pgsql"} {
		t.Run(driver, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("DB_DRIVER", driver)
			t.Setenv("DB_PORT", "")
			cfg, err := LoadConfig(tmp, "")
			if err != nil {
				t.Fatalf("LoadConfig(%s): %v", driver, err)
			}
			if cfg.DBPort != 5432 {
				t.Fatalf("DB_DRIVER=%s default DBPort = %d, want 5432", driver, cfg.DBPort)
			}
		})
	}
}
