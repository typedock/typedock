package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/fcgi"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/typedock/typedock/internal/admin"
	"github.com/typedock/typedock/internal/api"
	"github.com/typedock/typedock/internal/audit"
	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/cli"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	embedpkg "github.com/typedock/typedock/internal/embed"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/frontend"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/queue"
	"github.com/typedock/typedock/internal/reader"
	"github.com/typedock/typedock/internal/registry"
	"github.com/typedock/typedock/internal/s3client"
	"github.com/typedock/typedock/internal/search"
	"github.com/typedock/typedock/internal/seo"
	"github.com/typedock/typedock/internal/theme"
	"github.com/typedock/typedock/internal/update"
)

const httpShutdownTimeout = 10 * time.Second

type appGeneration struct {
	handler  http.Handler
	q        *queue.Queue
	db       *db.DB
	stopTick context.CancelFunc

	httpWG    sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

func (g *appGeneration) stopJobs() {
	if g == nil {
		return
	}
	if g.stopTick != nil {
		g.stopTick()
	}
	if g.q != nil {
		g.q.StopNewTicks()
	}
}

func (g *appGeneration) waitHTTP(ctx context.Context) error {
	if g == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		g.httpWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *appGeneration) waitDrained(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if err := g.waitHTTP(ctx); err != nil {
		return fmt.Errorf("wait for in-flight HTTP requests: %w", err)
	}
	if g.q != nil {
		if err := g.q.WaitInFlight(ctx); err != nil {
			return fmt.Errorf("wait for queue ticks: %w", err)
		}
	}
	return nil
}

func (g *appGeneration) closeDB(ctx context.Context) error {
	if g == nil || g.db == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		g.closeOnce.Do(func() {
			g.closeErr = g.db.Close()
		})
		done <- g.closeErr
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("close database: %w", ctx.Err())
	}
}

// reloadableApp wraps the live http.Handler and *db.DB so the installer can
// reconfigure storage/database (writing config.json) and swap in-process without restart.
type reloadableApp struct {
	rootDir          string
	dataDir          string
	logger           *slog.Logger
	disablePiggyback bool

	// reloadMu serializes Reload() calls only; StopNewJobs/Shutdown never wait on reloadMu.
	reloadMu sync.Mutex

	// genMu guards only fast pointer/list mutations and httpWG registration (never held across I/O or DB close).
	genMu      sync.RWMutex
	isTicker   bool
	lockedMode core.RuntimeMode
	currentGen *appGeneration
	retired    []*appGeneration
	closing    atomic.Bool

	// Optional test hooks for deterministic reload/shutdown concurrency verification.
	reloadBeforeSwapHook func()
	wrapHandlerHook      func(h http.Handler, database *db.DB) http.Handler
}

func (ra *reloadableApp) Mode() core.RuntimeMode {
	ra.genMu.RLock()
	defer ra.genMu.RUnlock()
	if ra.lockedMode == "" {
		return core.ModeStandard
	}
	return ra.lockedMode
}

func (ra *reloadableApp) DB() *db.DB {
	ra.genMu.RLock()
	defer ra.genMu.RUnlock()
	if ra.currentGen == nil {
		return nil
	}
	return ra.currentGen.db
}

func (ra *reloadableApp) Queue() *queue.Queue {
	ra.genMu.RLock()
	defer ra.genMu.RUnlock()
	if ra.currentGen == nil {
		return nil
	}
	return ra.currentGen.q
}

func newReloadableApp(rootDir, dataDir string, logger *slog.Logger) (*reloadableApp, error) {
	return newReloadableAppWithOptions(rootDir, dataDir, logger, false)
}

func newReloadableAppWithOptions(rootDir, dataDir string, logger *slog.Logger, disablePiggyback bool) (*reloadableApp, error) {
	ra := &reloadableApp{
		rootDir:          rootDir,
		dataDir:          dataDir,
		logger:           logger,
		disablePiggyback: disablePiggyback,
	}
	if _, err := ra.Reload(); err != nil {
		return nil, err
	}
	return ra, nil
}

func (ra *reloadableApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ra.genMu.RLock()
	gen := ra.currentGen
	if gen != nil {
		gen.httpWG.Add(1)
	}
	ra.genMu.RUnlock()

	if gen == nil {
		http.Error(w, "Application not initialized", http.StatusServiceUnavailable)
		return
	}
	defer gen.httpWG.Done()
	gen.handler.ServeHTTP(w, r)
}

func (ra *reloadableApp) Reload() (*auth.Service, error) {
	if ra.closing.Load() {
		return nil, errors.New("application is shutting down")
	}

	ra.reloadMu.Lock()
	defer ra.reloadMu.Unlock()

	if ra.closing.Load() {
		return nil, errors.New("application is shutting down")
	}

	cfg, err := core.LoadConfig(ra.rootDir, ra.dataDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	ra.genMu.RLock()
	prevMode := ra.lockedMode
	ra.genMu.RUnlock()
	if prevMode != "" && cfg.EffectiveMode() != prevMode {
		return nil, fmt.Errorf("runtime mode change from %q to %q is not allowed while running; restart process to change TYPEDOCK_MODE", prevMode, cfg.EffectiveMode())
	}
	if err := cfg.ValidateRuntime(core.RuntimeValidateWeb); err != nil {
		return nil, fmt.Errorf("invalid %s configuration: %w", cfg.EffectiveMode(), err)
	}
	switch cfg.EffectiveMode() {
	case core.ModeStateless:
		if err := cfg.EnsureWorkDirs(); err != nil {
			return nil, fmt.Errorf("ensure work dirs: %w", err)
		}
	case core.ModeManaged:
		if err := cfg.EnsureManagedDirs(); err != nil {
			return nil, fmt.Errorf("ensure managed dirs: %w", err)
		}
	default:
		if !cfg.SkipStartupInit {
			if err := cfg.EnsureDirs(); err != nil {
				return nil, fmt.Errorf("ensure dirs: %w", err)
			}
		}
	}
	database, err := db.Open(cfg)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := database.CheckSchemaCompatibility(); err != nil {
		return nil, fmt.Errorf("schema compatibility check failed: %w", errors.Join(err, database.Close()))
	}
	if cfg.RunsStartupInit() {
		if _, err := database.MigrateWithLock(); err != nil {
			return nil, fmt.Errorf("migrate db: %w", errors.Join(err, database.Close()))
		}
		if err := content.RecomputeReaderGateMetadata(context.Background(), database); err != nil {
			return nil, fmt.Errorf("recompute reader_gate metadata: %w", errors.Join(err, database.Close()))
		}
		if _, err := bootstrapFromEnv(database, ra.logger); err != nil {
			return nil, fmt.Errorf("bootstrap from env: %w", errors.Join(err, database.Close()))
		}
	}

	effectiveDisablePiggyback := !cfg.RunsWebJobs(ra.disablePiggyback)
	h, q, authSvc, err := buildApp(cfg, database, ra.logger, ra.Reload, effectiveDisablePiggyback)
	if err != nil {
		return nil, errors.Join(err, database.Close())
	}
	if ra.wrapHandlerHook != nil {
		h = ra.wrapHandlerHook(h, database)
	}
	if ra.reloadBeforeSwapHook != nil {
		ra.reloadBeforeSwapHook()
	}

	newGen := &appGeneration{
		handler: h,
		q:       q,
		db:      database,
	}

	ra.genMu.Lock()
	if ra.closing.Load() {
		ra.genMu.Unlock()
		if closeErr := database.Close(); closeErr != nil && ra.logger != nil {
			ra.logger.Warn("close aborted reload database failed", "err", closeErr)
		}
		return nil, errors.New("application is shutting down")
	}

	oldGen := ra.currentGen
	ra.lockedMode = cfg.EffectiveMode()
	ra.currentGen = newGen
	if ra.isTicker && q != nil && cfg.RunsWebJobs(false) {
		tickCtx, cancel := context.WithCancel(context.Background())
		newGen.stopTick = cancel
		q.StartBackgroundTicker(tickCtx, 30*time.Second)
	}
	if oldGen != nil {
		ra.retired = append(ra.retired, oldGen)
	}
	ra.genMu.Unlock()

	if oldGen != nil {
		oldGen.stopJobs()
		go ra.retireGeneration(oldGen)
	}

	return authSvc, nil
}

// retireGeneration drains all in-flight HTTP requests and queue ticks on an old generation
// before closing its database. The generation stays tracked in ra.retired until fully finished
// so Shutdown() always accounts for it.
func (ra *reloadableApp) retireGeneration(gen *appGeneration) {
	if err := gen.waitDrained(context.Background()); err != nil && ra.logger != nil {
		ra.logger.Warn("drain retired generation failed", "err", err)
	}
	if err := gen.closeDB(context.Background()); err != nil && ra.logger != nil {
		ra.logger.Warn("close retired database failed", "err", err)
	}
	ra.removeRetired(gen)
}

func (ra *reloadableApp) removeRetired(gen *appGeneration) {
	ra.genMu.Lock()
	defer ra.genMu.Unlock()
	for i, existing := range ra.retired {
		if existing == gen {
			ra.retired = append(ra.retired[:i], ra.retired[i+1:]...)
			break
		}
	}
}

func (ra *reloadableApp) StartTicker() {
	ra.genMu.Lock()
	defer ra.genMu.Unlock()
	if ra.closing.Load() {
		return
	}
	ra.isTicker = true
	if ra.currentGen != nil && ra.currentGen.stopTick == nil && ra.currentGen.q != nil && ra.lockedMode != core.ModeStateless {
		tickCtx, cancel := context.WithCancel(context.Background())
		ra.currentGen.stopTick = cancel
		ra.currentGen.q.StartBackgroundTicker(tickCtx, 30*time.Second)
	}
}

// StopNewJobs stops any new background ticker or piggyback ticks from starting across both
// the current and any previously reloaded generations. It never blocks on Reload().
func (ra *reloadableApp) StopNewJobs() {
	ra.closing.Store(true)
	ra.genMu.RLock()
	cur := ra.currentGen
	retired := append([]*appGeneration(nil), ra.retired...)
	ra.genMu.RUnlock()

	if cur != nil {
		cur.stopJobs()
	}
	for _, gen := range retired {
		gen.stopJobs()
	}
}

// Shutdown stops new jobs, waits within ctx for all in-flight HTTP requests and queue ticks
// across current and pre-reload generations, and closes all open databases within ctx.
func (ra *reloadableApp) Shutdown(ctx context.Context) error {
	ra.StopNewJobs()

	ra.genMu.RLock()
	cur := ra.currentGen
	retired := append([]*appGeneration(nil), ra.retired...)
	ra.genMu.RUnlock()

	for _, gen := range retired {
		if err := gen.waitDrained(ctx); err != nil {
			return fmt.Errorf("drain pre-reload generation: %w", err)
		}
	}
	if cur != nil {
		if err := cur.waitDrained(ctx); err != nil {
			return fmt.Errorf("drain active generation: %w", err)
		}
	}

	var errs []error
	for _, gen := range retired {
		if err := gen.closeDB(ctx); err != nil {
			errs = append(errs, fmt.Errorf("close pre-reload database: %w", err))
		} else {
			ra.removeRetired(gen)
		}
	}
	if cur != nil {
		if err := cur.closeDB(ctx); err != nil {
			errs = append(errs, fmt.Errorf("close database: %w", err))
		}
	}
	if len(errs) == 0 && ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}

func (ra *reloadableApp) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancel()
	if err := ra.Shutdown(ctx); err != nil && ra.logger != nil {
		ra.logger.Warn("application close failed", "err", err)
	}
}

func gracefulShutdownHTTP(ctx context.Context, srv *http.Server, app *reloadableApp) error {
	if app != nil {
		app.StopNewJobs()
	}
	var errs []error
	if srv != nil {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("http shutdown: %w", err))
		}
	}
	if app != nil {
		if err := app.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 && ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}

func main() {
	globalArgs, cliCmd, cliArgs, hasCLI := cli.SplitGlobalAndCLIArgs(os.Args[1:])

	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	var (
		httpAddr  = fs.String("http", ":8080", "HTTP listen address (standalone mode)")
		forceFCGI = fs.Bool("fcgi", false, "Force FastCGI mode")
		forceCGI  = fs.Bool("cgi", false, "Force CGI mode")
		rootDir   = fs.String("root", "", "Application root directory (defaults to executable or working dir)")
		dataDir   = fs.String("data", "", "Override storage/data directory")
		_         = fs.String("cli", "", "Run CLI command: migrate, seed, user, apikey, apply, export-state, search, doctor, check, theme, plugin, packages, backup, queue-work, check-update, update, rollback, version")
	)
	if err := fs.Parse(globalArgs); err != nil {
		os.Exit(1)
	}

	httpFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "http" {
			httpFlagSet = true
		}
	})
	listenAddr := resolveHTTPAddr(*httpAddr, httpFlagSet)

	if hasCLI {
		if cliCmd == "" {
			fmt.Fprintln(os.Stderr, "cli error: missing command after -cli")
			os.Exit(1)
		}
		if cliCmd == "version" {
			fmt.Printf("typedock %s\n", core.Version)
			return
		}
		if cliCmd == "packages" {
			if err := cli.PreflightPackagesArgs(cliArgs, os.Stderr); err != nil {
				if msg := err.Error(); msg != "" {
					fmt.Fprintf(os.Stderr, "cli error: %s\n", msg)
				}
				os.Exit(cli.ExitCode(err))
			}
		}
		resolvedRoot := resolveRootDir(*rootDir)
		cfg, err := core.LoadConfig(resolvedRoot, *dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
			os.Exit(1)
		}
		if !cfg.IsStandard() {
			if err := validateContainerCLICommand(cliCmd, cfg); err != nil {
				fmt.Fprintf(os.Stderr, "cli error: %s\n", err.Error())
				os.Exit(cli.ExitCode(err))
			}
			if cfg.IsManaged() {
				if err := cfg.EnsureManagedDirs(); err != nil {
					fmt.Fprintf(os.Stderr, "failed to create managed runtime directories: %v\n", err)
					os.Exit(1)
				}
			} else {
				if err := cfg.EnsureWorkDirs(); err != nil {
					fmt.Fprintf(os.Stderr, "failed to create stateless work directories: %v\n", err)
					os.Exit(1)
				}
			}
		} else {
			if err := cfg.EnsureDirs(); err != nil {
				fmt.Fprintf(os.Stderr, "failed to create runtime directories: %v\n", err)
				os.Exit(1)
			}
		}
		database, err := db.Open(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to open database: %v\n", err)
			os.Exit(1)
		}
		defer func() {
			if closeErr := database.Close(); closeErr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to close database: %v\n", closeErr)
			}
		}()

		if err := runCLI(cliCmd, cliArgs, cfg, database); err != nil {
			if msg := err.Error(); msg != "" {
				fmt.Fprintf(os.Stderr, "cli error: %s\n", msg)
			}
			os.Exit(cli.ExitCode(err))
		}
		return
	}

	resolvedRoot := resolveRootDir(*rootDir)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	isFCGI := *forceFCGI || (!*forceCGI && core.IsFastCGI())
	isCGI := !isFCGI && (*forceCGI || core.IsCGI())
	resolvedMode, modeErr := core.ResolveRuntimeMode(os.LookupEnv)
	if modeErr != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize application: %v\n", modeErr)
		os.Exit(1)
	}
	if (isFCGI || isCGI) && !resolvedMode.AllowsFastCGICGI() {
		fmt.Fprintf(os.Stderr, "failed to initialize application: TYPEDOCK_MODE=%s is not supported under FastCGI or CGI; use standalone HTTP mode or unset TYPEDOCK_MODE (or set TYPEDOCK_MODE=standard)\n", resolvedMode)
		os.Exit(1)
	}
	if isCGI {
		// Limit OS threads per CGI process to respect shared hosting RLimitNPROC / LVE limits.
		runtime.GOMAXPROCS(1)
	}

	app, err := newReloadableAppWithOptions(resolvedRoot, *dataDir, logger, isCGI)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize application: %v\n", err)
		os.Exit(1)
	}

	if isFCGI {
		defer app.Close()
		if err := fcgi.Serve(nil, app); err != nil {
			logger.Error("fcgi serve error", "err", err)
			os.Exit(1)
		}
		return
	}
	if isCGI {
		defer app.Close()
		if err := cgi.Serve(app); err != nil {
			logger.Error("cgi serve error", "err", err)
			os.Exit(1)
		}
		return
	}

	if app.Mode() != core.ModeStateless {
		app.StartTicker()
	}

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           app,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("TypeDock listening", "addr", listenAddr, "root", resolvedRoot)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	shutdownErr := gracefulShutdownHTTP(shutdownCtx, srv, app)
	cancel()
	if shutdownErr != nil {
		logger.Error("graceful shutdown failed", "err", shutdownErr)
		os.Exit(1)
	}
}

func buildAppHandler(cfg *core.Config, database *db.DB, logger *slog.Logger) (http.Handler, error) {
	h, _, _, err := buildApp(cfg, database, logger, nil, false)
	return h, err
}

func buildApp(
	cfg *core.Config,
	database *db.DB,
	logger *slog.Logger,
	onReload func() (*auth.Service, error),
	disablePiggyback bool,
) (http.Handler, *queue.Queue, *auth.Service, error) {
	core.ConfigureTrustedProxies(cfg.TrustedProxies)

	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	menuSvc := content.NewMenuService(database, siteSvc)
	authSvc := auth.NewService(database, cfg.SessionSecret)
	authSvc.SetEncryptionKey(cfg.AppKey)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)
	var pStore *pkgstore.Store
	if cfg.UsesObjectMedia() {
		storageDrv, err := buildObjectStorage(cfg)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("init object storage: %w", err)
		}
		mediaSvc.ConfigureStateless(storageDrv, filepath.Join(cfg.EffectiveWorkDir(), "tmp"), cfg.MediaBaseURL)
		pStore = pkgstore.NewStore(database, storageDrv, cfg.EffectiveWorkDir())
		pStore.SyncGenFunc = func() string { return siteSvc.SyncGen("packages") }
	} else if cfg.MediaBaseURL != "" {
		mediaSvc.SetMediaBaseURL(cfg.MediaBaseURL)
	}
	slotSvc := component.NewSlotService(database)
	readerScopeSvc := reader.NewScopeService(database)
	readerPassMgr := reader.NewPassManager(cfg.SessionSecret)
	readerSvc := reader.NewService(readerScopeSvc, readerPassMgr, postSvc, logger)
	readerSvc.SiteLanguage = func() string { return siteSvc.Info().Language }

	queueSvc := queue.New(database, logger)
	queueSvc.RegisterDefaults(postSvc, authSvc)

	themeLoader := theme.NewLoader(cfg.ThemesDir, siteSvc, slotSvc)
	themeLoader.PkgStore = pStore
	themeLoader.MediaBaseURL = cfg.MediaBaseURL
	themeSettings := theme.NewSettingsService(siteSvc)
	themeEngine := theme.NewEngine(themeLoader, themeSettings, menuSvc, siteSvc)
	themeEngine.MediaBaseURL = cfg.MediaBaseURL

	compRegistry := component.NewRegistry()
	component.RegisterCoreComponents(compRegistry, component.ProviderDeps{
		Posts:            postSvc,
		Categories:       catSvc,
		Tags:             tagSvc,
		Menus:            menuSvc,
		Users:            authSvc,
		Site:             siteSvc,
		RenderReaderGate: readerSvc.RenderGateHTML,
	})
	cacheStore := cache.NewStore(filepath.Join(cfg.EffectiveWorkDir(), "cache"))
	extClient := core.NewSafeHTTPClient(10 * time.Second)
	if externalHTTPClientOverride != nil {
		extClient = externalHTTPClientOverride
	}
	httpFetcher := cache.NewHTTPFetcher(cacheStore, extClient, logger)
	extSvc := external.NewServiceWithFetcher(database, cfg.AppKey, httpFetcher)
	extSvc.BasePath = cfg.AppBasePath

	embedLoader := embedpkg.NewLoader(cfg.EmbedsDir)
	embedLoader.PkgStore = pStore
	embedSvc := embedpkg.NewService(database, embedLoader, cacheStore)
	embedRenderer := &embedpkg.Renderer{
		Loader:        embedLoader,
		Cache:         cacheStore,
		Site:          siteSvc,
		Posts:         postSvc,
		Categories:    catSvc,
		Tags:          tagSvc,
		ThemeLoader:   themeLoader,
		ThemeSettings: themeSettings,
		MediaBaseURL:  cfg.MediaBaseURL,
	}
	var searchSvc *search.Service
	postSvc.OnChange = func() {
		embedSvc.ClearCache()
		if searchSvc != nil {
			searchSvc.Invalidate()
		}
		if cfg.UsesPackageStore() {
			siteSvc.BumpSyncGen("content")
		}
	}
	extSvc.RegisterComponent(compRegistry)
	compRenderer := component.NewRenderer(compRegistry, slotSvc, themeEngine)
	readerSvc.RenderFormBlock = func(formSlug string) (string, error) {
		return compRenderer.Render("form", map[string]any{"name": formSlug, "slug": formSlug}, &component.RenderContext{
			BasePath: cfg.AppBasePath,
		})
	}

	mailSvc := mail.NewService(siteSvc, cfg.AppKey)
	wireCoreModules(cfg, database, siteSvc, mediaSvc, queueSvc, mailSvc)
	pluginMgr := plugin.NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, mediaSvc, compRegistry, logger)
	pluginMgr.PkgStore = pStore
	if cfg.UsesPackageStore() {
		pluginMgr.Cache.SetMaxTTL(5 * time.Minute)
		if statelessSyncIntervalOverride > 0 {
			pluginMgr.SyncInterval = statelessSyncIntervalOverride
		}
	}
	postSvc.OnLifecycle = pluginMgr.HandlePostLifecycle
	pluginMgr.BindMailProvider(mailSvc)
	pluginMgr.BindExternalService(extSvc)
	pluginMgr.BindQueue(queueSvc)
	pluginMgr.BindReaderService(readerSvc)
	queueSvc.ExternalRefresh = extSvc.RefreshDueSources
	pluginMgr.ListThemeSlots = func() []plugin.ThemeSlotOption {
		m, err := themeLoader.Active()
		if err != nil || m == nil {
			return nil
		}
		keys := make([]string, 0, len(m.Slots))
		for k := range m.Slots {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]plugin.ThemeSlotOption, 0, len(keys))
		for _, k := range keys {
			out = append(out, plugin.ThemeSlotOption{Key: k, Label: m.Slots[k].Label})
		}
		return out
	}
	native.RegisterAll(pluginMgr)
	pluginMgr.BootAll()

	regClient := registryClientOverride
	if regClient == nil {
		if rc, rcErr := registry.NewClientFromConfig(cfg, siteSvc); rcErr == nil {
			regClient = rc
		} else if logger != nil {
			logger.Warn("registry client configuration invalid; official plugin catalog will fail closed", "err", rcErr)
		}
	}

	adminHandler, err := admin.NewHandler(admin.Handler{
		Config:            cfg,
		DB:                database,
		Auth:              authSvc,
		Site:              siteSvc,
		Posts:             postSvc,
		Categories:        catSvc,
		Tags:              tagSvc,
		Menus:             menuSvc,
		Media:             mediaSvc,
		ThemeLoader:       themeLoader,
		ThemeSettings:     themeSettings,
		Components:        compRegistry,
		Slots:             slotSvc,
		Plugins:           pluginMgr,
		Registry:          regClient,
		Reader:            readerSvc,
		External:          extSvc,
		Embeds:            embedSvc,
		EmbedLoader:       embedLoader,
		HTTPFetcher:       httpFetcher,
		Queue:             queueSvc,
		Mail:              mailSvc,
		OnConfigReload:    onReload,
		StorageHTTPClient: mediaStorageHTTPClientOverride,
		ImportHTTPClient:  importHTTPClientOverride,
	})
	if err != nil {
		return nil, nil, nil, err
	}

	seoSvc := seo.NewService(cfg, siteSvc, postSvc, catSvc, tagSvc)
	seoSvc.External = extSvc

	syncPackages := func(force bool) {
		if pluginMgr.SyncPackagesIfNeeded(force) {
			if pStore != nil {
				pStore.InvalidateMetaCache()
			}
			themeLoader.InvalidateCache()
			embedLoader.InvalidateCache()
		}
	}

	searchSvc = search.NewService(postSvc, catSvc, tagSvc, siteSvc, extSvc, pluginMgr, cacheStore)
	frontendHandler := &frontend.Handler{
		Config:     cfg,
		DB:         database,
		Site:       siteSvc,
		Posts:      postSvc,
		Categories: catSvc,
		Tags:       tagSvc,
		Users:      authSvc,
		Media:      mediaSvc,
		PkgStore:   pStore,
		Engine:     themeEngine,
		Components: compRenderer,
		SEO:        seoSvc,
		External:   extSvc,
		Reader:     readerSvc,
		Search:     searchSvc,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"status":"ok"}`)); err != nil {
			slog.Debug("write healthz response failed", "err", err)
		}
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		writeReady := func(status int, payload string) {
			if status != http.StatusOK {
				w.WriteHeader(status)
			}
			if _, wErr := w.Write([]byte(payload)); wErr != nil {
				slog.Debug("write readyz response failed", "err", wErr)
			}
		}
		if err := database.PingContext(r.Context()); err != nil {
			writeReady(http.StatusServiceUnavailable, `{"status":"not_ready","reason":"database_unavailable"}`)
			return
		}
		if cfg.UsesPackageStore() {
			st, err := database.MigrationStatus()
			if err != nil || !st.UpToDate {
				writeReady(http.StatusServiceUnavailable, `{"status":"not_ready","reason":"schema_not_ready"}`)
				return
			}
			if _, err := themeLoader.LoadActiveStrict(); err != nil {
				writeReady(http.StatusServiceUnavailable, `{"status":"not_ready","reason":"active_theme_unavailable"}`)
				return
			}
			if err := pluginMgr.CheckReadiness(r.Context()); err != nil {
				writeReady(http.StatusServiceUnavailable, `{"status":"not_ready","reason":"active_plugin_unavailable"}`)
				return
			}
			if err := embedLoader.CheckActivePackagesReady(r.Context()); err != nil {
				writeReady(http.StatusServiceUnavailable, `{"status":"not_ready","reason":"active_embed_unavailable"}`)
				return
			}
		}
		writeReady(http.StatusOK, `{"status":"ready"}`)
	})

	// Plugin public routes (/plugins/{slug}/...)
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.HandleFunc(method+" /plugins/{slug}", pluginMgr.HandlePublicRoute)
		mux.HandleFunc(method+" /plugins/{slug}/{sub...}", pluginMgr.HandlePublicRoute)
	}

	auditSvc := audit.NewService(database)
	apiHandler := &api.Handler{
		Audit:       auditSvc,
		Config:      cfg,
		Logger:      logger,
		Auth:        authSvc,
		Site:        siteSvc,
		Posts:       postSvc,
		Categories:  catSvc,
		Tags:        tagSvc,
		Media:       mediaSvc,
		ThemeLoader: themeLoader,
		Components:  compRegistry,
		External:    extSvc,
	}
	embedHandler := &embedpkg.Handler{
		Config:   cfg,
		Service:  embedSvc,
		Renderer: embedRenderer,
		Auth:     authSvc,
	}

	apiHandler.Register(mux)
	adminHandler.Register(mux)
	seoSvc.Register(mux)
	embedHandler.Register(mux)
	readerSvc.Register(mux)
	frontendHandler.Register(mux)

	var handler http.Handler = mux
	if cfg.RunsWebJobs(disablePiggyback) {
		handler = queueSvc.PiggybackMiddleware(60 * time.Second)(handler)
	}
	handler = pluginMgr.RedirectMiddleware()(handler)
	if cfg.UsesPackageStore() {
		handler = statelessPackageSyncMiddleware(syncPackages)(handler)
	}
	handler = core.GzipMiddleware()(handler)
	handler = core.SecurityHeadersMiddleware()(handler)
	handler = frontendHandler.LocaleMiddleware(handler)
	handler = core.BasePathMiddleware(cfg.AppBasePath)(handler)
	handler = core.RequestLoggerMiddleware(logger)(handler)
	handler = core.RecoveryMiddleware(logger)(handler)
	return handler, queueSvc, authSvc, nil
}

func ensureSchemaForCLI(cfg *core.Config, database *db.DB) error {
	if cfg != nil && cfg.IsStateless() {
		if err := database.CheckSchemaCompatibility(); err != nil {
			return err
		}
		st, err := database.MigrationStatus()
		if err != nil {
			return fmt.Errorf("check schema migrations: %w", err)
		}
		if !st.UpToDate {
			return fmt.Errorf("database schema is not up to date (%d pending migrations); run `-cli migrate` first", st.PendingCount)
		}
		return nil
	}
	_, err := database.MigrateWithLock()
	return err
}

func validateContainerCLICommand(cmd string, cfg *core.Config) error {
	modeName := cfg.EffectiveMode()
	switch cmd {
	case "backup", "restore":
		return fmt.Errorf("`-cli %s` is disabled in %s mode; use external database snapshots and object storage retention", cmd, modeName)
	case "update", "rollback":
		return fmt.Errorf("`-cli %s` is disabled in %s mode; deploy a new container image to update or roll back", cmd, modeName)
	case "migrate", "seed":
		return cfg.ValidateRuntime(core.RuntimeValidateInitCLI)
	case "doctor":
		return nil
	default:
		return cfg.ValidateRuntime(core.RuntimeValidateWorkerCLI)
	}
}

func runCLI(cmd string, args []string, cfg *core.Config, database *db.DB) error {
	switch cmd {
	case "migrate":
		migFS := flag.NewFlagSet("migrate", flag.ContinueOnError)
		statusOnly := migFS.Bool("status", false, "Show migration status without modifying schema")
		jsonOut := migFS.Bool("json", false, "Emit JSON output (with -status)")
		if err := migFS.Parse(args); err != nil {
			return err
		}
		if *statusOnly {
			st, err := database.MigrationStatus()
			if err != nil {
				return err
			}
			if *jsonOut {
				return cli.WriteJSON(os.Stdout, st)
			}
			fmt.Printf("Driver: %s | Applied: %d | Pending: %d | UpToDate: %v\n",
				st.Driver, st.AppliedCount, st.PendingCount, st.UpToDate)
			for _, p := range st.Pending {
				fmt.Printf("  [PENDING] %s\n", p)
			}
			return nil
		}
		res, err := database.MigrateWithLock()
		if err != nil {
			return err
		}
		fmt.Printf("Migrations complete: %d applied\n", len(res.Applied))
		for _, m := range res.Applied {
			fmt.Printf("  + %s\n", m)
		}
		return nil
	case "seed":
		seedFS := flag.NewFlagSet("seed", flag.ContinueOnError)
		seedEmail := seedFS.String("email", "admin@example.com", "Admin email for -cli seed")
		seedPass := seedFS.String("password", "", "Admin password for -cli seed")
		seedDemo := seedFS.Bool("demo", true, "Include demo content for -cli seed")
		seedLocale := seedFS.String("site-language", "", "Default public language for a new site")
		if err := seedFS.Parse(args); err != nil {
			return err
		}
		email, pass, demo := *seedEmail, *seedPass, *seedDemo
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		hasUsers, err := database.HasUsers()
		if err != nil {
			return err
		}
		opts := db.SeedOptions{
			SiteName:        "TypeDock",
			SiteLanguage:    *seedLocale,
			SiteDescription: "Fast, declarative CMS powered by Go",
			WithDemo:        demo,
		}
		generatedPass := false
		if !hasUsers {
			if pass == "" {
				pass = os.Getenv("TYPEDOCK_ADMIN_PASSWORD")
			}
			if pass == "" {
				if cfg != nil && cfg.RequiresExplicitSeedPassword() {
					return fmt.Errorf("TYPEDOCK_ADMIN_PASSWORD (or -password) is required for initial admin creation in %s mode", cfg.EffectiveMode())
				}
				pass = core.GenerateKey()[:24]
				generatedPass = true
			}
			opts.AdminEmail = email
			opts.AdminName = "Admin"
			opts.AdminPassword = pass
		}
		id, err := database.SeedInitial(opts)
		if err != nil {
			return err
		}
		if id != "" {
			fmt.Printf("Seeded initial site & admin user (%s)\n", email)
			if generatedPass {
				fmt.Printf("Generated initial admin password (save now, shown once): %s\n", pass)
			}
		} else {
			fmt.Println("Seeded site options & demo content (admin user already exists)")
		}
		return nil
	case "user":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		authSvc := auth.NewService(database, cfg.SessionSecret)
		authSvc.SetEncryptionKey(cfg.AppKey)
		return cli.RunUser(args, authSvc, os.Stdin, os.Stdout, os.Stderr)
	case "apikey":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		authSvc := auth.NewService(database, cfg.SessionSecret)
		return cli.RunAPIKey(args, authSvc, os.Stdout, os.Stderr)
	case "apply":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		eng, err := buildStateEngine(cfg, database)
		if err != nil {
			return err
		}
		return cli.RunApply(args, eng, os.Stdout, os.Stderr)
	case "export-state":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		eng, err := buildStateEngine(cfg, database)
		if err != nil {
			return err
		}
		return cli.RunExportState(args, eng, os.Stdout, os.Stderr)
	case "search":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		return cli.RunSearch(args, cfg, database, os.Stdout, os.Stderr)
	case "doctor":
		authSvc := auth.NewService(database, cfg.SessionSecret)
		return cli.RunDoctor(args, cfg, database, authSvc, os.Stdout, os.Stderr)
	case "check":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		return cli.RunCheck(args, cfg, database, os.Stdout, os.Stderr)
	case "packages":
		return cli.RunPackages(args, cli.PackagesDeps{
			Config: cfg,
			DB:     database,
			EnsureSchema: func() error {
				return ensureSchemaForCLI(cfg, database)
			},
			BuildStorage: func() (media.KeyedStorageDriver, error) {
				return buildObjectStorage(cfg)
			},
			RegisterNative: native.RegisterAll,
		}, os.Stdout, os.Stderr)
	case "theme":
		return cli.RunTheme(args, cfg, os.Stdout, os.Stderr)
	case "plugin":
		return cli.RunPlugin(args, cfg, os.Stdout, os.Stderr)
	case "backup":
		if cfg != nil && !cfg.AllowsLocalBackup() {
			return fmt.Errorf("`-cli backup` is disabled in %s mode; use external database snapshots and object storage retention", cfg.EffectiveMode())
		}
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		return cli.RunBackup(args, cfg, database, os.Stdout, os.Stderr)
	case "queue-work":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		siteSvc := content.NewSiteService(database)
		postSvc := content.NewPostService(database)
		catSvc := content.NewCategoryService(database)
		tagSvc := content.NewTagService(database)
		authSvc := auth.NewService(database, cfg.SessionSecret)
		mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)

		var pStore *pkgstore.Store
		if cfg.UsesObjectMedia() {
			drv, err := buildObjectStorage(cfg)
			if err != nil {
				return fmt.Errorf("init object storage: %w", err)
			}
			mediaSvc.ConfigureStateless(drv, filepath.Join(cfg.EffectiveWorkDir(), "tmp"), cfg.MediaBaseURL)
			pStore = pkgstore.NewStore(database, drv, cfg.EffectiveWorkDir())
		}

		cacheStore := cache.NewStore(filepath.Join(cfg.EffectiveWorkDir(), "cache"))
		httpFetcher := cache.NewHTTPFetcher(cacheStore, core.NewSafeHTTPClient(10*time.Second), slog.Default())
		extSvc := external.NewServiceWithFetcher(database, cfg.AppKey, httpFetcher)
		extSvc.BasePath = cfg.AppBasePath
		q := queue.New(database, slog.Default())
		q.RegisterDefaults(postSvc, authSvc)
		q.ExternalRefresh = extSvc.RefreshDueSources

		mailSvc := mail.NewService(siteSvc, cfg.AppKey)
		wireCoreModules(cfg, database, siteSvc, mediaSvc, q, mailSvc)
		pluginMgr := plugin.NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, mediaSvc, component.NewRegistry(), slog.Default())
		pluginMgr.PkgStore = pStore
		if cfg.UsesPackageStore() {
			pluginMgr.Cache.SetMaxTTL(5 * time.Minute)
		}
		postSvc.OnLifecycle = pluginMgr.HandlePostLifecycle
		pluginMgr.BindMailProvider(mailSvc)
		pluginMgr.BindExternalService(extSvc)
		pluginMgr.BindQueue(q)
		native.RegisterAll(pluginMgr)
		pluginMgr.BootAll()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		res, err := q.Tick(ctx, 100)
		if err != nil {
			return err
		}
		if res.PublishedScheduled > 0 && cfg.UsesPackageStore() {
			siteSvc.BumpSyncGen("content")
		}
		if err := authSvc.PruneExpiredSessions(); err != nil {
			slog.Warn("prune expired sessions failed", "err", err)
		}
		if err := authSvc.PruneExpiredPasswordResetTokens(); err != nil {
			slog.Warn("prune expired password reset tokens failed", "err", err)
		}
		fmt.Printf("Queue work complete: published_scheduled=%d processed=%d succeeded=%d failed=%d external_refreshed=%d external_refresh_failed=%d\n",
			res.PublishedScheduled, res.Processed, res.Succeeded, res.Failed, res.ExternalRefreshed, res.ExternalRefreshFailed)
		return nil
	case "check-update":
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		upd := update.NewUpdater(cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		chk, err := upd.CheckLatest(ctx, cfg.UpdateManifestURL)
		if err != nil {
			return err
		}
		fmt.Printf("current=%s latest=%s update_available=%v platform=%s\n",
			chk.CurrentVersion, chk.LatestVersion, chk.UpdateAvailable, chk.Platform)
		return nil
	case "update":
		if cfg != nil && !cfg.AllowsSelfUpdate() {
			return fmt.Errorf("`-cli update` is disabled in %s mode; deploy a new container image to update", cfg.EffectiveMode())
		}
		if err := ensureSchemaForCLI(cfg, database); err != nil {
			return err
		}
		upd := update.NewUpdater(cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		chk, err := upd.CheckLatest(ctx, cfg.UpdateManifestURL)
		if err != nil {
			return err
		}
		if !chk.UpdateAvailable {
			fmt.Printf("Already up to date (%s)\n", chk.CurrentVersion)
			return nil
		}
		res, err := upd.Apply(ctx, chk, "", "")
		if err != nil {
			return err
		}
		fmt.Printf("Updated to %s (binary=%s db_backup=%s verification=%s assets=%d)\n",
			res.Version, res.TargetBinary, res.DBBackupPath, res.Verification, res.AssetsUpdated)
		return nil
	case "rollback":
		if cfg != nil && !cfg.AllowsSelfUpdate() {
			return fmt.Errorf("`-cli rollback` is disabled in %s mode; switch back to the previous container image in your deployment", cfg.EffectiveMode())
		}
		if err := update.NewUpdater(cfg).Rollback(""); err != nil {
			return err
		}
		fmt.Println("Rolled back binary and admin assets from previous backup")
		return nil
	default:
		return fmt.Errorf("unknown cli command: %q (supported: migrate, seed, user, apikey, apply, export-state, search, doctor, check, theme, plugin, packages, backup, queue-work, check-update, update, rollback, version)", cmd)
	}
}

// wireCoreModules binds built-in core media and backup services that were previously
// toggled as native plugins:
//   - Standard-mode S3/R2 storage driver on mediaSvc (falls back to local disk when unconfigured)
//   - Upload image optimizer hook on mediaSvc (all modes; respects enabled toggle + legacy fallback)
//   - Scheduled backup periodic job on queueSvc (standard mode only)
func wireCoreModules(
	cfg *core.Config,
	database *db.DB,
	siteSvc *content.SiteService,
	mediaSvc *media.Service,
	queueSvc *queue.Queue,
	mailSvc *mail.Service,
) {
	if mediaSvc != nil && siteSvc != nil {
		if cfg == nil || !cfg.UsesObjectMedia() {
			drv := native.NewCloudStorageDriver(siteSvc)
			if mediaStorageHTTPClientOverride != nil {
				drv.TestHTTPClient = mediaStorageHTTPClientOverride
			}
			mediaSvc.SetStorageDriver(drv)
		}
		mediaSvc.SetOptimizerHook(native.NewImageOptimizerHook(siteSvc))
	}
	if queueSvc != nil && (cfg == nil || cfg.AllowsLocalBackup()) {
		backupRunner := native.NewCoreBackupService(cfg, database, siteSvc, mailSvc)
		if mediaStorageHTTPClientOverride != nil {
			backupRunner.TestHTTPClient = mediaStorageHTTPClientOverride
		}
		queueSvc.RegisterPeriodic("backup:scheduled", backupRunner.HandlePeriodicTick)
	}
}

func buildObjectStorage(cfg *core.Config) (media.KeyedStorageDriver, error) {
	if statelessStorageOverride != nil {
		return statelessStorageOverride, nil
	}
	client, drvName, err := s3client.NewFromCoreConfig(cfg)
	if err != nil {
		return nil, err
	}
	return media.NewS3KeyedStorage(client, drvName), nil
}

func resolveRootDir(explicit string) string {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err == nil {
			return abs
		}
		return explicit
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if filepath.Base(exeDir) == "public" {
			parent := filepath.Dir(exeDir)
			if _, err := os.Stat(filepath.Join(parent, "themes")); err == nil {
				return parent
			}
		}
		if _, err := os.Stat(filepath.Join(exeDir, "themes")); err == nil {
			return exeDir
		}
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func statelessPackageSyncMiddleware(syncFn func(force bool)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if syncFn == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if !skipStatelessPackageSyncPath(p) {
				force := r.URL.Query().Get("preview") == "1" ||
					strings.HasPrefix(p, "/admin/") || p == "/admin"
				syncFn(force)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func skipStatelessPackageSyncPath(p string) bool {
	if p == "/healthz" || p == "/readyz" || p == "/favicon.ico" {
		return true
	}
	for _, prefix := range []string{"/assets/", "/uploads/", "/themes/", "/admin/assets/", "/admin/dist/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

var (
	externalHTTPClientOverride     *http.Client
	statelessStorageOverride       media.KeyedStorageDriver
	statelessSyncIntervalOverride  time.Duration
	registryClientOverride         *registry.Client
	mediaStorageHTTPClientOverride *http.Client
	importHTTPClientOverride       *http.Client
)
