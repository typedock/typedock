package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/s3client"
)

// BackupHTTPClient allows unit tests to inject a custom HTTP client for S3 operations.
var BackupHTTPClient *http.Client

// RunBackup dispatches `-cli backup <create|list|verify|restore> [flags]`.
func RunBackup(args []string, cfg *core.Config, database *db.DB, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return &ExitError{Code: 1, Err: errors.New("backup requires a subcommand: create, list, verify, or restore")}
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch sub {
	case "create":
		return runBackupCreate(rest, cfg, database, stdout, stderr)
	case "list":
		return runBackupList(rest, cfg, database, stdout, stderr)
	case "verify":
		return runBackupVerify(rest, stdout, stderr)
	case "restore":
		return runBackupRestore(rest, cfg, database, stdout, stderr)
	case "help", "-h", "--help":
		_, err := fmt.Fprintln(stdout, "Usage: typedock -cli backup <create|list|verify|restore> [flags]")
		return err
	default:
		return &ExitError{Code: 1, Err: fmt.Errorf("unknown backup subcommand %q (expected create, list, verify, or restore)", sub)}
	}
}

type s3Flags struct {
	endpoint  *string
	region    *string
	bucket    *string
	accessKey *string
	secretKey *string
	prefix    *string
	pathStyle *bool
}

func registerS3Flags(fs *flag.FlagSet) s3Flags {
	return s3Flags{
		endpoint:  fs.String("s3-endpoint", "", "S3/R2 endpoint URL (overrides saved settings / BACKUP_S3_ENDPOINT)"),
		region:    fs.String("s3-region", "", "S3 region (default: auto / BACKUP_S3_REGION)"),
		bucket:    fs.String("s3-bucket", "", "S3 bucket name (overrides saved settings / BACKUP_S3_BUCKET)"),
		accessKey: fs.String("s3-access-key", "", "S3 access key ID (or BACKUP_S3_ACCESS_KEY)"),
		secretKey: fs.String("s3-secret-key", "", "S3 secret access key (or BACKUP_S3_SECRET_KEY)"),
		prefix:    fs.String("s3-prefix", "", "S3 backup key prefix (or BACKUP_S3_PREFIX)"),
		pathStyle: fs.Bool("s3-path-style", true, "Use path-style S3 URLs"),
	}
}

func (f s3Flags) resolve(site *content.SiteService) (s3client.Config, string, error) {
	// Start from saved settings if available.
	var baseCfg s3client.Config
	var prefix string
	if site != nil {
		rs := backup.LoadRemoteSettings(site)
		prefix = rs.S3Prefix
		if resolved, err := backup.ResolveS3Config(site, rs); err == nil {
			baseCfg = resolved
		}
	}

	applyStr := func(dst *string, flagVal, envName string) {
		if v := strings.TrimSpace(flagVal); v != "" {
			*dst = v
		} else if *dst == "" {
			if ev := strings.TrimSpace(os.Getenv(envName)); ev != "" {
				*dst = ev
			}
		}
	}
	applyStr(&baseCfg.Endpoint, *f.endpoint, "BACKUP_S3_ENDPOINT")
	applyStr(&baseCfg.Region, *f.region, "BACKUP_S3_REGION")
	applyStr(&baseCfg.Bucket, *f.bucket, "BACKUP_S3_BUCKET")
	applyStr(&baseCfg.AccessKey, *f.accessKey, "BACKUP_S3_ACCESS_KEY")
	applyStr(&baseCfg.SecretKey, *f.secretKey, "BACKUP_S3_SECRET_KEY")
	applyStr(&prefix, *f.prefix, "BACKUP_S3_PREFIX")
	if !baseCfg.PathStyle {
		baseCfg.PathStyle = *f.pathStyle
	}
	if baseCfg.Region == "" {
		baseCfg.Region = "auto"
	}
	prefix = s3client.NormalizePrefix(prefix)
	baseCfg.Prefix = prefix

	if !baseCfg.IsConfigured() {
		return s3client.Config{}, "", errors.New("S3 settings are incomplete (configure in Backup plugin or pass -s3-endpoint, -s3-bucket, -s3-access-key, -s3-secret-key / BACKUP_S3_* env vars)")
	}
	return baseCfg, prefix, nil
}

func runBackupCreate(args []string, cfg *core.Config, database *db.DB, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	compFlag := fs.String("components", "", "Comma-separated components (default: safe set; 'all' includes secrets)")
	includeSecrets := fs.Bool("include-secrets", false, "Include APP_KEY and encrypted/plugin secrets in the archive")
	excludeBundled := fs.Bool("exclude-bundled", true, "Exclude bundled default themes, plugins, and embeds")
	note := fs.String("note", "", "Optional note stored in manifest.json")
	outPath := fs.String("out", "", "Explicit output ZIP path (default: <DataDir>/backups/typedock-backup-...zip)")
	uploadS3 := fs.Bool("upload-s3", false, "Upload created backup archive to configured S3/R2 storage")
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	s3f := registerS3Flags(fs)
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	components, err := backup.ParseComponents(*compFlag)
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if *includeSecrets && !backup.HasComponent(components, backup.ComponentSecrets) {
		components = append(components, backup.ComponentSecrets)
	}

	ctx := context.Background()
	res, err := backup.Create(ctx, cfg, database, backup.CreateOptions{
		Components:     components,
		Note:           *note,
		OutputPath:     *outPath,
		ExcludeBundled: *excludeBundled,
	})
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	var s3Key string
	if *uploadS3 {
		site := content.NewSiteService(database)
		s3Cfg, prefix, err := s3f.resolve(site)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		if prefix == "" {
			prefix = backup.GenerateS3BackupPrefix(time.Now().UTC())
		}
		client, err := backup.NewS3Client(s3Cfg, BackupHTTPClient)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		s3Key, err = backup.UploadToS3(ctx, client, prefix, res.Path)
		if err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("upload backup to S3: %w", err)}
		}
	}

	if *jsonOut {
		payload := map[string]any{
			"id":               res.ID,
			"filename":         res.Filename,
			"path":             res.Path,
			"size_bytes":       res.SizeBytes,
			"components":       res.Manifest.Components,
			"includes_secrets": res.Manifest.IncludesSecrets,
			"s3_key":           s3Key,
		}
		if len(res.Warnings) > 0 {
			payload["warnings"] = res.Warnings
		}
		return WriteJSON(stdout, payload)
	}
	if _, err := fmt.Fprintf(stdout, "Created backup: %s (%d bytes)\n", res.Path, res.SizeBytes); err != nil {
		return err
	}
	if s3Key != "" {
		if _, err := fmt.Fprintf(stdout, "Uploaded to S3: %s\n", s3Key); err != nil {
			return err
		}
	}
	for _, w := range res.Warnings {
		if _, err := fmt.Fprintf(stderr, "Warning: %s\n", w); err != nil {
			return err
		}
	}
	return nil
}

func runBackupList(args []string, cfg *core.Config, database *db.DB, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	remote := fs.Bool("remote", false, "List backups stored in S3/R2 instead of local backups directory")
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	s3f := registerS3Flags(fs)
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	type listItem struct {
		Location   string `json:"location"`
		Name       string `json:"name"`
		SizeBytes  int64  `json:"size_bytes"`
		ModifiedAt string `json:"modified_at"`
	}
	var items []listItem

	if *remote {
		var site *content.SiteService
		if database != nil {
			site = content.NewSiteService(database)
		}
		s3Cfg, prefix, err := s3f.resolve(site)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		client, err := backup.NewS3Client(s3Cfg, BackupHTTPClient)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		objs, err := backup.ListRemoteBackups(context.Background(), client, prefix)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		for _, o := range objs {
			items = append(items, listItem{
				Location:   "s3",
				Name:       o.Key,
				SizeBytes:  o.Size,
				ModifiedAt: o.LastModified.UTC().Format(time.RFC3339),
			})
		}
	} else {
		entries, err := os.ReadDir(cfg.BackupsDir())
		if err != nil && !os.IsNotExist(err) {
			return &ExitError{Code: 1, Err: err}
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".zip") || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			items = append(items, listItem{
				Location:   "local",
				Name:       e.Name(),
				SizeBytes:  fi.Size(),
				ModifiedAt: fi.ModTime().UTC().Format(time.RFC3339),
			})
		}
	}

	if *jsonOut {
		return WriteJSON(stdout, items)
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(stdout, "No backups found.")
		return err
	}
	for _, it := range items {
		if _, err := fmt.Fprintf(stdout, "[%s] %s  (%d bytes)  %s\n", it.Location, it.Name, it.SizeBytes, it.ModifiedAt); err != nil {
			return err
		}
	}
	return nil
}

func runBackupVerify(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if fs.NArg() < 1 {
		return &ExitError{Code: 1, Err: errors.New("backup verify requires <archive.zip>")}
	}
	zipPath := strings.TrimSpace(fs.Arg(0))
	m, err := backup.VerifyArchive(zipPath)
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if *jsonOut {
		return WriteJSON(stdout, m)
	}
	_, err = fmt.Fprintf(stdout, "Verified OK: format=v%d typedock=%s schema=%s driver=%s files=%d secrets=%v components=%v\n",
		m.FormatVersion, m.TypeDockVersion, m.SchemaVersion, m.SourceDBDriver, len(m.Files), m.IncludesSecrets, m.Components)
	return err
}

func runBackupRestore(args []string, cfg *core.Config, database *db.DB, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fromS3 := fs.String("from-s3", "", "Download and restore backup directly from S3 key")
	compFlag := fs.String("components", "", "Comma-separated components to restore (default: all non-secret components present in archive)")
	withoutUsers := fs.Bool("without-users", false, "Skip restoring users and api_keys")
	withoutMail := fs.Bool("without-mail", false, "Skip restoring mail settings")
	includeSecrets := fs.Bool("include-secrets", false, "Restore secrets and re-seal encrypted credentials with destination APP_KEY")
	defaultAuthor := fs.String("default-author", "", "User ID to assign orphaned posts/media to when users are not restored")
	newURL := fs.String("new-url", "", "Destination site URL for optional URL rewriting")
	rewriteURLs := fs.Bool("rewrite-urls", false, "Rewrite manifest.app_url occurrences to -new-url during restore")
	force := fs.Bool("force", false, "Allow overwriting existing database content")
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	s3f := registerS3Flags(fs)
	if err := fs.Parse(args); err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	var zipPath string
	if key := strings.TrimSpace(*fromS3); key != "" {
		var site *content.SiteService
		if database != nil {
			site = content.NewSiteService(database)
		}
		s3Cfg, _, err := s3f.resolve(site)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		client, err := backup.NewS3Client(s3Cfg, BackupHTTPClient)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		tmpFile := filepath.Join(os.TempDir(), "typedock-s3-restore-"+core.NewID()+".zip")
		if err := client.DownloadFile(context.Background(), key, tmpFile); err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("download %q from S3: %w", key, err)}
		}
		zipPath = tmpFile
		defer func() {
			if rmErr := os.Remove(tmpFile); rmErr != nil && !os.IsNotExist(rmErr) {
				if _, wErr := fmt.Fprintf(stderr, "warning: remove temp file %s: %v\n", tmpFile, rmErr); wErr != nil {
					return
				}
			}
		}()
	} else if fs.NArg() >= 1 {
		zipPath = strings.TrimSpace(fs.Arg(0))
	} else {
		return &ExitError{Code: 1, Err: errors.New("backup restore requires <archive.zip> or -from-s3 <key>")}
	}

	components := []backup.Component{}
	if strings.TrimSpace(*compFlag) != "" {
		parsed, err := backup.ParseComponents(*compFlag)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		components = parsed
	} else {
		m, err := backup.InspectArchive(zipPath)
		if err != nil {
			return &ExitError{Code: 1, Err: err}
		}
		for _, c := range m.Components {
			if c == backup.ComponentSecrets && !*includeSecrets {
				continue
			}
			components = append(components, c)
		}
	}
	if *includeSecrets && !backup.HasComponent(components, backup.ComponentSecrets) {
		components = append(components, backup.ComponentSecrets)
	}
	if *withoutUsers {
		components = removeComponent(components, backup.ComponentUsers)
	}
	if *withoutMail {
		components = removeComponent(components, backup.ComponentMail)
	}
	if len(components) == 0 {
		return &ExitError{Code: 1, Err: errors.New("no components left to restore after applying exclusions")}
	}

	res, err := backup.Restore(context.Background(), cfg, database, zipPath, backup.RestoreOptions{
		Components:      components,
		Force:           *force,
		DefaultAuthorID: strings.TrimSpace(*defaultAuthor),
		NewURL:          strings.TrimSpace(*newURL),
		RewriteURLs:     *rewriteURLs,
	})
	if err != nil {
		return &ExitError{Code: 1, Err: err}
	}

	if *jsonOut {
		return WriteJSON(stdout, res)
	}
	if _, err := fmt.Fprintf(stdout, "Restored components=%v files=%d\n", res.RestoredComponents, res.RestoredFiles); err != nil {
		return err
	}
	for _, w := range res.Warnings {
		if _, err := fmt.Fprintf(stderr, "Warning: %s\n", w); err != nil {
			return err
		}
	}
	return nil
}

func removeComponent(list []backup.Component, target backup.Component) []backup.Component {
	var out []backup.Component
	for _, c := range list {
		if c != target && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}
