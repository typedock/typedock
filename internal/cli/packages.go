package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
)

const packagesUsage = "usage: typedock -cli packages <install|rebuild> [flags]\n  install  -file <path>\n  rebuild  [-kind theme|plugin|embed] [-slug <slug>]"

// PackagesDeps provides runtime dependencies for `-cli packages` subcommands.
type PackagesDeps struct {
	Config         *core.Config
	DB             *db.DB
	EnsureSchema   func() error
	BuildStorage   func() (media.KeyedStorageDriver, error)
	RegisterNative func(*plugin.Manager)
}

type singleFileFlag struct {
	set   bool
	value string
}

func (f *singleFileFlag) String() string {
	return f.value
}

func (f *singleFileFlag) Set(v string) error {
	if f.set {
		return errors.New("-file may only be specified once")
	}
	f.set = true
	f.value = v
	return nil
}

// PreflightPackagesArgs validates `-cli packages` arguments and local input files
// before opening databases or creating runtime directories.
func PreflightPackagesArgs(args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return &ExitError{Code: 1, Err: errors.New(packagesUsage)}
	}
	switch strings.TrimSpace(args[0]) {
	case "install":
		filePath, err := parsePackagesInstallArgs(args[1:], stderr)
		if err != nil {
			return err
		}
		return validateLocalZipFile(filePath)
	case "rebuild":
		_, _, err := parsePackagesRebuildArgs(args[1:], stderr)
		return err
	default:
		return &ExitError{Code: 1, Err: fmt.Errorf("unknown packages subcommand %q\n%s", args[0], packagesUsage)}
	}
}

// RunPackages executes `-cli packages <install|rebuild> ...`.
func RunPackages(args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return &ExitError{Code: 1, Err: errors.New(packagesUsage)}
	}
	switch strings.TrimSpace(args[0]) {
	case "install":
		return runPackagesInstall(args[1:], deps, stdout, stderr)
	case "rebuild":
		return runPackagesRebuild(args[1:], deps, stdout, stderr)
	default:
		return &ExitError{Code: 1, Err: fmt.Errorf("unknown packages subcommand %q\n%s", args[0], packagesUsage)}
	}
}

func parsePackagesInstallArgs(args []string, stderr io.Writer) (string, error) {
	fs := flag.NewFlagSet("packages install", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	var fileFlag singleFileFlag
	fs.Var(&fileFlag, "file", "Path to a local plugin ZIP archive")
	if err := fs.Parse(args); err != nil {
		return "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages install: %w (usage: typedock -cli packages install -file <path>)", err),
		}
	}
	if fs.NArg() > 0 {
		return "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages install: unexpected extra arguments %q; pass exactly one local ZIP via -file <path>", strings.Join(fs.Args(), " ")),
		}
	}
	filePath := strings.TrimSpace(fileFlag.value)
	if filePath == "" {
		return "", &ExitError{
			Code: 1,
			Err:  errors.New("packages install: -file <path> is required (usage: typedock -cli packages install -file <path>)"),
		}
	}
	if filePath == "-" {
		return "", &ExitError{
			Code: 1,
			Err:  errors.New("packages install: standard input '-' is not supported; pass a local .zip file path"),
		}
	}
	if isURLInput(filePath) {
		return "", &ExitError{
			Code: 1,
			Err:  errors.New("packages install: URLs are not supported; download the archive first and pass a local .zip file path"),
		}
	}
	return filePath, nil
}

func parsePackagesRebuildArgs(args []string, stderr io.Writer) (kind string, slug string, err error) {
	fs := flag.NewFlagSet("packages rebuild", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	kindFlag := fs.String("kind", "", "Optional package kind filter (theme, plugin, embed)")
	slugFlag := fs.String("slug", "", "Optional package slug filter")
	if err := fs.Parse(args); err != nil {
		return "", "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages rebuild: %w (usage: typedock -cli packages rebuild [-kind theme|plugin|embed] [-slug <slug>])", err),
		}
	}
	if fs.NArg() > 0 {
		return "", "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages rebuild: unexpected extra arguments %q", strings.Join(fs.Args(), " ")),
		}
	}
	return strings.TrimSpace(*kindFlag), strings.TrimSpace(*slugFlag), nil
}

func isURLInput(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"http:", "https:", "file:", "ftp:", "data:"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func validateLocalZipFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return &ExitError{Code: 1, Err: formatFileOpenError(path, err)}
	}
	if err := checkLocalZipFileInfo(path, info); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
}

func readLocalZipFile(path string) (raw []byte, err error) {
	// Stat before Open so FIFOs, directories, devices, and oversized files are rejected
	// without blocking or reading the archive body.
	statInfo, err := os.Stat(path)
	if err != nil {
		return nil, &ExitError{Code: 1, Err: formatFileOpenError(path, err)}
	}
	if err := checkLocalZipFileInfo(path, statInfo); err != nil {
		return nil, &ExitError{Code: 1, Err: err}
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, &ExitError{Code: 1, Err: formatFileOpenError(path, err)}
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()
	openInfo, err := f.Stat()
	if err != nil {
		return nil, &ExitError{Code: 1, Err: fmt.Errorf("packages install: stat %q: %w", path, err)}
	}
	if err := checkLocalZipFileInfo(path, openInfo); err != nil {
		return nil, &ExitError{Code: 1, Err: err}
	}
	raw, err = io.ReadAll(io.LimitReader(f, pkgstore.MaxZipBytes+1))
	if err != nil {
		return nil, &ExitError{Code: 1, Err: fmt.Errorf("packages install: read %q: %w; verify file permissions and retry", path, err)}
	}
	if len(raw) == 0 {
		return nil, &ExitError{Code: 1, Err: fmt.Errorf("packages install: %q is empty; pass a valid plugin .zip file", path)}
	}
	if int64(len(raw)) > pkgstore.MaxZipBytes {
		return nil, &ExitError{Code: 1, Err: fmt.Errorf("packages install: %q exceeds maximum ZIP size (%d bytes); reduce archive size and retry", path, pkgstore.MaxZipBytes)}
	}
	return raw, nil
}

func checkLocalZipFileInfo(path string, info os.FileInfo) error {
	if info.IsDir() {
		return fmt.Errorf("packages install: %q is a directory; pass a local plugin .zip file", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("packages install: %q is not a regular file; pass a local plugin .zip file", path)
	}
	if info.Size() <= 0 {
		return fmt.Errorf("packages install: %q is empty; pass a valid plugin .zip file", path)
	}
	if info.Size() > pkgstore.MaxZipBytes {
		return fmt.Errorf("packages install: %q exceeds maximum ZIP size (%d bytes); reduce archive size and retry", path, pkgstore.MaxZipBytes)
	}
	return nil
}

func formatFileOpenError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("packages install: file %q does not exist; check the path relative to the current working directory", path)
	}
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("packages install: cannot read %q (permission denied); check file permissions", path)
	}
	return fmt.Errorf("packages install: open %q: %w", path, err)
}

func runPackagesInstall(args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	filePath, err := parsePackagesInstallArgs(args, stderr)
	if err != nil {
		return err
	}
	rawZip, err := readLocalZipFile(filePath)
	if err != nil {
		return err
	}
	if deps.Config == nil || deps.DB == nil {
		return &ExitError{Code: 1, Err: errors.New("packages install: runtime configuration and database are required")}
	}
	if deps.EnsureSchema != nil {
		if err := deps.EnsureSchema(); err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages install: %s", sanitizeCLIError(err))}
		}
	}

	siteSvc := content.NewSiteService(deps.DB)
	var pStore *pkgstore.Store
	storageTarget := "filesystem"
	if deps.Config.Stateless {
		storageTarget = "pkgstore"
		if deps.BuildStorage == nil {
			return &ExitError{Code: 1, Err: errors.New("packages install: stateless object storage is not configured; check TYPEDOCK_MEDIA_URI and S3_AUTH")}
		}
		drv, err := deps.BuildStorage()
		if err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages install: initialize stateless object storage: %s; check storage configuration and credentials", sanitizeCLIError(err))}
		}
		pStore = pkgstore.NewStore(deps.DB, drv, deps.Config.EffectiveWorkDir())
		pStore.SyncGenFunc = func() string { return siteSvc.SyncGen("packages") }
	}

	mgr := plugin.NewManager(deps.Config, deps.DB, siteSvc, nil, nil, nil, nil, nil, nil)
	mgr.PkgStore = pStore
	if deps.RegisterNative != nil {
		deps.RegisterNative(mgr)
	} else {
		native.RegisterAll(mgr)
	}

	man, err := mgr.InstallNewZipBytes(rawZip, "")
	if err != nil {
		return &ExitError{Code: 1, Err: formatPackagesInstallError(err)}
	}

	if _, err := fmt.Fprintf(stdout, "Installed plugin %s %s (%s, disabled)\n", man.Slug, man.Version, storageTarget); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
}

func runPackagesRebuild(args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	if deps.Config == nil || !deps.Config.Stateless {
		return &ExitError{Code: 1, Err: errors.New("`-cli packages rebuild` is only applicable when TYPEDOCK_STATELESS=true")}
	}
	kind, slug, err := parsePackagesRebuildArgs(args, stderr)
	if err != nil {
		return err
	}
	if deps.EnsureSchema != nil {
		if err := deps.EnsureSchema(); err != nil {
			return &ExitError{Code: 1, Err: fmt.Errorf("packages rebuild: %s", sanitizeCLIError(err))}
		}
	}
	if deps.BuildStorage == nil {
		return &ExitError{Code: 1, Err: errors.New("packages rebuild: stateless object storage is not configured")}
	}
	drv, err := deps.BuildStorage()
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages rebuild: %s", sanitizeCLIError(err))}
	}
	pStore := pkgstore.NewStore(deps.DB, drv, deps.Config.EffectiveWorkDir())
	n, err := pStore.RebuildRuntime(context.Background(), kind, slug)
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages rebuild: %s", sanitizeCLIError(err))}
	}
	siteSvc := content.NewSiteService(deps.DB)
	siteSvc.BumpSyncGen("packages")
	if _, err := fmt.Fprintf(stdout, "Rebuilt %d package runtime bundle(s) to format v%d\n", n, pkgstore.RuntimeFormatVersion); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
}

func formatPackagesInstallError(err error) error {
	var postErr *plugin.PostPublishError
	if errors.As(err, &postErr) {
		return fmt.Errorf("packages install: %s", sanitizeCLIError(postErr))
	}
	if errors.Is(err, plugin.ErrPluginConflict) {
		return fmt.Errorf("packages install: %s; in-place replacement is not supported by this command (existing files and settings were left unchanged)", sanitizeCLIError(err))
	}
	return fmt.Errorf("packages install: %s", sanitizeCLIError(err))
}

var (
	dsnURLCredentialsRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@]+)@`)
	mysqlDSNCredRe      = regexp.MustCompile(`([^\s:@/]+):([^\s@/]+)@(tcp|unix)\(`)
)

func sanitizeCLIError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = dsnURLCredentialsRe.ReplaceAllString(msg, "${1}[REDACTED]@")
	msg = mysqlDSNCredRe.ReplaceAllString(msg, "[REDACTED]@${3}(")
	return msg
}
