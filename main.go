package main

import (
	"context"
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
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/queue"
	"github.com/typedock/typedock/internal/reader"
	"github.com/typedock/typedock/internal/search"
	"github.com/typedock/typedock/internal/seo"
	"github.com/typedock/typedock/internal/theme"
	"github.com/typedock/typedock/internal/update"
)

// reloadableApp wraps the live http.Handler and *db.DB so the installer can
// reconfigure storage/database (writing config.json) and swap in-process without restart.
type reloadableApp struct {
	rootDir          string
	dataDir          string
	logger           *slog.Logger
	isTicker         bool
	disablePiggyback bool

	mu        sync.Mutex
	currentDB *db.DB
	currentQ  *queue.Queue
	stopTick  context.CancelFunc
	handler   atomic.Pointer[http.Handler]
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
	if h := ra.handler.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	http.Error(w, "Application not initialized", http.StatusServiceUnavailable)
}

func (ra *reloadableApp) Reload() (*auth.Service, error) {
	ra.mu.Lock()
	defer ra.mu.Unlock()

	cfg, err := core.LoadConfig(ra.rootDir, ra.dataDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if !cfg.SkipStartupInit {
		if err := cfg.EnsureDirs(); err != nil {
			return nil, fmt.Errorf("ensure dirs: %w", err)
		}
	}
	database, err := db.Open(cfg)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if !cfg.SkipStartupInit {
		if _, err := database.Migrate(); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("migrate db: %w", err)
		}
		if _, err := bootstrapFromEnv(database, ra.logger); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("bootstrap from env: %w", err)
		}
	}

	h, q, authSvc, err := buildApp(cfg, database, ra.logger, ra.Reload, ra.disablePiggyback)
	if err != nil {
		_ = database.Close()
		return nil, err
	}

	oldDB := ra.currentDB
	if ra.stopTick != nil {
		ra.stopTick()
		ra.stopTick = nil
	}

	ra.currentDB = database
	ra.currentQ = q
	ra.handler.Store(&h)

	if ra.isTicker && q != nil {
		tickCtx, cancel := context.WithCancel(context.Background())
		ra.stopTick = cancel
		q.StartBackgroundTicker(tickCtx, 30*time.Second)
	}

	if oldDB != nil {
		go func(d *db.DB) {
			time.Sleep(500 * time.Millisecond)
			_ = d.Close()
		}(oldDB)
	}

	return authSvc, nil
}

func (ra *reloadableApp) StartTicker() {
	ra.mu.Lock()
	defer ra.mu.Unlock()
	ra.isTicker = true
	if ra.stopTick == nil && ra.currentQ != nil {
		tickCtx, cancel := context.WithCancel(context.Background())
		ra.stopTick = cancel
		ra.currentQ.StartBackgroundTicker(tickCtx, 30*time.Second)
	}
}

func (ra *reloadableApp) Close() {
	ra.mu.Lock()
	defer ra.mu.Unlock()
	if ra.stopTick != nil {
		ra.stopTick()
		ra.stopTick = nil
	}
	if ra.currentDB != nil {
		_ = ra.currentDB.Close()
		ra.currentDB = nil
	}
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
		_         = fs.String("cli", "", "Run CLI command: migrate, seed, user, apikey, apply, export-state, search, doctor, check, theme, plugin, backup, queue-work, check-update, update, rollback, version")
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
		resolvedRoot := resolveRootDir(*rootDir)
		cfg, err := core.LoadConfig(resolvedRoot, *dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
			os.Exit(1)
		}
		if err := cfg.EnsureDirs(); err != nil {
			fmt.Fprintf(os.Stderr, "failed to create runtime directories: %v\n", err)
			os.Exit(1)
		}
		database, err := db.Open(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to open database: %v\n", err)
			os.Exit(1)
		}
		defer database.Close()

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
	if isCGI {
		// Limit OS threads per CGI process to respect shared hosting RLimitNPROC / LVE limits.
		runtime.GOMAXPROCS(1)
	}

	app, err := newReloadableAppWithOptions(resolvedRoot, *dataDir, logger, isCGI)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize application: %v\n", err)
		os.Exit(1)
	}
	defer app.Close()

	if isFCGI {
		if err := fcgi.Serve(nil, app); err != nil {
			logger.Error("fcgi serve error", "err", err)
			os.Exit(1)
		}
		return
	}
	if isCGI {
		if err := cgi.Serve(app); err != nil {
			logger.Error("cgi serve error", "err", err)
			os.Exit(1)
		}
		return
	}

	app.StartTicker()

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
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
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
	slotSvc := component.NewSlotService(database)
	readerScopeSvc := reader.NewScopeService(database)
	readerPassMgr := reader.NewPassManager(cfg.SessionSecret)
	readerSvc := reader.NewService(readerScopeSvc, readerPassMgr, postSvc, logger)
	readerSvc.SiteLanguage = func() string { return siteSvc.Info().Language }

	queueSvc := queue.New(database, logger)
	queueSvc.RegisterDefaults(postSvc, authSvc)

	themeLoader := theme.NewLoader(cfg.ThemesDir, siteSvc, slotSvc)
	themeSettings := theme.NewSettingsService(siteSvc)
	themeEngine := theme.NewEngine(themeLoader, themeSettings, menuSvc, siteSvc)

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
	cacheStore := cache.NewStore(filepath.Join(cfg.DataDir, "cache"))
	extClient := core.NewSafeHTTPClient(10 * time.Second)
	if externalHTTPClientOverride != nil {
		extClient = externalHTTPClientOverride
	}
	httpFetcher := cache.NewHTTPFetcher(cacheStore, extClient, logger)
	extSvc := external.NewServiceWithFetcher(database, cfg.AppKey, httpFetcher)
	extSvc.BasePath = cfg.AppBasePath

	embedLoader := embedpkg.NewLoader(cfg.EmbedsDir)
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
	}
	var searchSvc *search.Service
	postSvc.OnChange = func() {
		embedSvc.ClearCache()
		if searchSvc != nil {
			searchSvc.Invalidate()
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
	pluginMgr := plugin.NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, mediaSvc, compRegistry, logger)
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

	adminHandler, err := admin.NewHandler(admin.Handler{
		Config:         cfg,
		DB:             database,
		Auth:           authSvc,
		Site:           siteSvc,
		Posts:          postSvc,
		Categories:     catSvc,
		Tags:           tagSvc,
		Menus:          menuSvc,
		Media:          mediaSvc,
		ThemeLoader:    themeLoader,
		ThemeSettings:  themeSettings,
		Components:     compRegistry,
		Slots:          slotSvc,
		Plugins:        pluginMgr,
		Reader:         readerSvc,
		External:       extSvc,
		Embeds:         embedSvc,
		EmbedLoader:    embedLoader,
		HTTPFetcher:    httpFetcher,
		Queue:          queueSvc,
		Mail:           mailSvc,
		OnConfigReload: onReload,
	})
	if err != nil {
		return nil, nil, nil, err
	}

	seoSvc := seo.NewService(cfg, siteSvc, postSvc, catSvc, tagSvc)
	seoSvc.External = extSvc

	searchSvc = search.NewService(postSvc, catSvc, tagSvc, siteSvc, extSvc, pluginMgr, cacheStore)
	frontendHandler := &frontend.Handler{
		Config:     cfg,
		DB:         database,
		Site:       siteSvc,
		Posts:      postSvc,
		Categories: catSvc,
		Tags:       tagSvc,
		Users:      authSvc,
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
	if !disablePiggyback {
		handler = queueSvc.PiggybackMiddleware(60 * time.Second)(handler)
	}
	handler = pluginMgr.RedirectMiddleware()(handler)
	handler = core.GzipMiddleware()(handler)
	handler = core.SecurityHeadersMiddleware()(handler)
	handler = frontendHandler.LocaleMiddleware(handler)
	handler = core.BasePathMiddleware(cfg.AppBasePath)(handler)
	handler = core.RequestLoggerMiddleware(logger)(handler)
	handler = core.RecoveryMiddleware(logger)(handler)
	return handler, queueSvc, authSvc, nil
}

func runCLI(cmd string, args []string, cfg *core.Config, database *db.DB) error {
	switch cmd {
	case "migrate":
		res, err := database.Migrate()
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
		if _, err := database.Migrate(); err != nil {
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
		if _, err := database.Migrate(); err != nil {
			return err
		}
		authSvc := auth.NewService(database, cfg.SessionSecret)
		authSvc.SetEncryptionKey(cfg.AppKey)
		return cli.RunUser(args, authSvc, os.Stdin, os.Stdout, os.Stderr)
	case "apikey":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		authSvc := auth.NewService(database, cfg.SessionSecret)
		return cli.RunAPIKey(args, authSvc, os.Stdout, os.Stderr)
	case "apply":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		return cli.RunApply(args, buildStateEngine(cfg, database), os.Stdout, os.Stderr)
	case "export-state":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		return cli.RunExportState(args, buildStateEngine(cfg, database), os.Stdout, os.Stderr)
	case "search":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		return cli.RunSearch(args, cfg, database, os.Stdout, os.Stderr)
	case "doctor":
		authSvc := auth.NewService(database, cfg.SessionSecret)
		return cli.RunDoctor(args, cfg, database, authSvc, os.Stdout, os.Stderr)
	case "check":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		return cli.RunCheck(args, cfg, database, os.Stdout, os.Stderr)
	case "theme":
		return cli.RunTheme(args, cfg, os.Stdout, os.Stderr)
	case "plugin":
		return cli.RunPlugin(args, cfg, os.Stdout, os.Stderr)
	case "backup":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		return cli.RunBackup(args, cfg, database, os.Stdout, os.Stderr)
	case "queue-work":
		if _, err := database.Migrate(); err != nil {
			return err
		}
		siteSvc := content.NewSiteService(database)
		postSvc := content.NewPostService(database)
		catSvc := content.NewCategoryService(database)
		tagSvc := content.NewTagService(database)
		authSvc := auth.NewService(database, cfg.SessionSecret)
		mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)

		cacheStore := cache.NewStore(filepath.Join(cfg.DataDir, "cache"))
		httpFetcher := cache.NewHTTPFetcher(cacheStore, core.NewSafeHTTPClient(10*time.Second), slog.Default())
		extSvc := external.NewServiceWithFetcher(database, cfg.AppKey, httpFetcher)
		extSvc.BasePath = cfg.AppBasePath
		q := queue.New(database, slog.Default())
		q.RegisterDefaults(postSvc, authSvc)
		q.ExternalRefresh = extSvc.RefreshDueSources

		mailSvc := mail.NewService(siteSvc, cfg.AppKey)
		pluginMgr := plugin.NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, mediaSvc, component.NewRegistry(), slog.Default())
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
		if _, err := database.Migrate(); err != nil {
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
		if _, err := database.Migrate(); err != nil {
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
		if err := update.NewUpdater(cfg).Rollback(""); err != nil {
			return err
		}
		fmt.Println("Rolled back binary and admin assets from previous backup")
		return nil
	default:
		return fmt.Errorf("unknown cli command: %q (supported: migrate, seed, user, apikey, apply, export-state, search, doctor, check, theme, plugin, backup, queue-work, check-update, update, rollback, version)", cmd)
	}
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

var externalHTTPClientOverride *http.Client
