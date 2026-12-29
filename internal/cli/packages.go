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

const packagesUsage = "usage: typedock -cli packages <list|install|enable|disable|remove|rebuild> [flags]\n" +
	"  list     [-json]\n" +
	"  install  -file <path>\n" +
	"  enable   plugin/<slug>\n" +
	"  disable  plugin/<slug>\n" +
	"  remove   plugin/<slug>\n" +
	"  rebuild  [-kind theme|plugin|embed] [-slug <slug>]"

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
	case "list":
		_, err := parsePackagesListArgs(args[1:], stderr)
		return err
	case "install":
		filePath, err := parsePackagesInstallArgs(args[1:], stderr)
		if err != nil {
			return err
		}
		return validateLocalZipFile(filePath)
	case "enable":
		_, err := parsePluginTargetArg("enable", args[1:], stderr)
		return err
	case "disable":
		_, err := parsePluginTargetArg("disable", args[1:], stderr)
		return err
	case "remove":
		_, err := parsePluginTargetArg("remove", args[1:], stderr)
		return err
	case "rebuild":
		_, _, err := parsePackagesRebuildArgs(args[1:], stderr)
		return err
	default:
		return &ExitError{Code: 1, Err: fmt.Errorf("unknown packages subcommand %q\n%s", args[0], packagesUsage)}
	}
}

// RunPackages executes `-cli packages <list|install|enable|disable|remove|rebuild> ...`.
func RunPackages(args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return &ExitError{Code: 1, Err: errors.New(packagesUsage)}
	}
	switch strings.TrimSpace(args[0]) {
	case "list":
		return runPackagesList(args[1:], deps, stdout, stderr)
	case "install":
		return runPackagesInstall(args[1:], deps, stdout, stderr)
	case "enable":
		return runPackagesToggle("enable", "Enabled", true, args[1:], deps, stdout, stderr)
	case "disable":
		return runPackagesToggle("disable", "Disabled", false, args[1:], deps, stdout, stderr)
	case "remove":
		return runPackagesRemove(args[1:], deps, stdout, stderr)
	case "rebuild":
		return runPackagesRebuild(args[1:], deps, stdout, stderr)
	default:
		return &ExitError{Code: 1, Err: fmt.Errorf("unknown packages subcommand %q\n%s", args[0], packagesUsage)}
	}
}

func parsePackagesListArgs(args []string, stderr io.Writer) (asJSON bool, err error) {
	fs := flag.NewFlagSet("packages list", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return false, &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages list: %w (usage: typedock -cli packages list [-json])", err),
		}
	}
	if fs.NArg() > 0 {
		return false, &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages list: unexpected extra arguments %q", strings.Join(fs.Args(), " ")),
		}
	}
	return *jsonOut, nil
}

func parsePluginTargetArg(subcmd string, args []string, stderr io.Writer) (string, error) {
	fs := flag.NewFlagSet("packages "+subcmd, flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}
	if err := fs.Parse(args); err != nil {
		return "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages %s: %w (usage: typedock -cli packages %s plugin/<slug>)", subcmd, err, subcmd),
		}
	}
	if fs.NArg() != 1 {
		return "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages %s: expected a single target plugin/<slug> (usage: typedock -cli packages %s plugin/<slug>)", subcmd, subcmd),
		}
	}
	return parsePluginRef(subcmd, fs.Arg(0))
}

func parsePluginRef(subcmd, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "plugin/") {
		return "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages %s: target %q must use the plugin/<slug> format", subcmd, raw),
		}
	}
	slug := strings.TrimPrefix(s, "plugin/")
	if err := pkgstore.ValidateSlug(slug); err != nil {
		return "", &ExitError{
			Code: 1,
			Err:  fmt.Errorf("packages %s: %w", subcmd, err),
		}
	}
	return slug, nil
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

func buildPackagesManager(subcmd string, deps PackagesDeps) (*plugin.Manager, string, error) {
	if deps.Config == nil || deps.DB == nil {
		return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: runtime configuration and database are required", subcmd)}
	}
	if deps.EnsureSchema != nil {
		if err := deps.EnsureSchema(); err != nil {
			return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %s", subcmd, sanitizeCLIError(err))}
		}
	}

	siteSvc := content.NewSiteService(deps.DB)
	var pStore *pkgstore.Store
	storageTarget := "filesystem"
	if deps.Config.Stateless {
		storageTarget = "pkgstore"
		if deps.BuildStorage == nil {
			return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: stateless object storage is not configured; check TYPEDOCK_MEDIA_URI and S3_AUTH", subcmd)}
		}
		drv, err := deps.BuildStorage()
		if err != nil {
			return nil, "", &ExitError{Code: 1, Err: fmt.Errorf("packages %s: initialize stateless object storage: %s; check storage configuration and credentials", subcmd, sanitizeCLIError(err))}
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
	return mgr, storageTarget, nil
}

func runPackagesList(args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	asJSON, err := parsePackagesListArgs(args, stderr)
	if err != nil {
		return err
	}
	mgr, _, err := buildPackagesManager("list", deps)
	if err != nil {
		return err
	}
	items, err := mgr.ListManaged()
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages list: %s", sanitizeCLIError(err))}
	}
	if asJSON {
		return WriteJSON(stdout, map[string]any{"plugins": items})
	}
	if len(items) == 0 {
		_, err = fmt.Fprintln(stdout, "No plugins installed.")
		return err
	}
	for _, it := range items {
		state := "disabled"
		if it.Enabled {
			state = "enabled"
		}
		origin := it.Origin
		if it.Modified {
			origin += " (modified)"
		}
		if _, err := fmt.Fprintf(stdout, "plugin/%-24s  %-10s  %-8s  origin=%s\n", it.Slug, it.Version, state, origin); err != nil {
			return &ExitError{Code: 1, Err: err}
		}
	}
	return nil
}

func runPackagesToggle(subcmd, pastTense string, enable bool, args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	slug, err := parsePluginTargetArg(subcmd, args, stderr)
	if err != nil {
		return err
	}
	mgr, _, err := buildPackagesManager(subcmd, deps)
	if err != nil {
		return err
	}
	var toggleErr error
	if enable {
		toggleErr = mgr.Enable(slug)
	} else {
		toggleErr = mgr.Disable(slug)
	}
	if toggleErr != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages %s: %s", subcmd, sanitizeCLIError(toggleErr))}
	}
	if _, err := fmt.Fprintf(stdout, "%s plugin %s\n", pastTense, slug); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
}

func runPackagesRemove(args []string, deps PackagesDeps, stdout, stderr io.Writer) error {
	slug, err := parsePluginTargetArg("remove", args, stderr)
	if err != nil {
		return err
	}
	mgr, storageTarget, err := buildPackagesManager("remove", deps)
	if err != nil {
		return err
	}
	if err := mgr.RemoveManagedPlugin(context.Background(), slug); err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("packages remove: %s", sanitizeCLIError(err))}
	}
	if _, err := fmt.Fprintf(stdout, "Removed plugin %s (%s; settings and KV preserved)\n", slug, storageTarget); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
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
	mgr, storageTarget, err := buildPackagesManager("install", deps)
	if err != nil {
		return err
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
