package main

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/typedock/typedock/internal/audit"
	"github.com/typedock/typedock/internal/cache"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/state"
	"github.com/typedock/typedock/internal/theme"
)

func buildStateEngine(cfg *core.Config, database *db.DB) (*state.Engine, error) {
	siteSvc := content.NewSiteService(database)
	postSvc := content.NewPostService(database)
	catSvc := content.NewCategoryService(database)
	tagSvc := content.NewTagService(database)
	menuSvc := content.NewMenuService(database, siteSvc)
	slotSvc := component.NewSlotService(database)
	mediaSvc := media.NewService(database, cfg.UploadsDir(), cfg.UploadMaxBytes)

	var pStore *pkgstore.Store
	if cfg != nil && cfg.UsesObjectMedia() {
		drv, err := buildObjectStorage(cfg)
		if err != nil {
			return nil, fmt.Errorf("init object storage: %w", err)
		}
		mediaSvc.ConfigureStateless(drv, filepath.Join(cfg.EffectiveWorkDir(), "tmp"), cfg.MediaBaseURL)
		pStore = pkgstore.NewStore(database, drv, cfg.EffectiveWorkDir())
		pStore.SyncGenFunc = func() string { return siteSvc.SyncGen("packages") }
	} else if cfg != nil && cfg.MediaBaseURL != "" {
		mediaSvc.SetMediaBaseURL(cfg.MediaBaseURL)
	}
	wireCoreModules(cfg, database, siteSvc, mediaSvc, nil, nil)
	postSvc.OnChange = func() {
		if cfg != nil && cfg.UsesPackageStore() {
			siteSvc.BumpSyncGen("content")
		}
	}

	themeLoader := theme.NewLoader(cfg.ThemesDir, siteSvc, slotSvc)
	if pStore != nil {
		themeLoader.PkgStore = pStore
		themeLoader.MediaBaseURL = cfg.MediaBaseURL
	}
	themeSettings := theme.NewSettingsService(siteSvc)

	cacheStore := cache.NewStore(filepath.Join(cfg.EffectiveWorkDir(), "cache"))
	httpFetcher := cache.NewHTTPFetcher(cacheStore, core.NewSafeHTTPClient(10*time.Second), slog.Default())
	extSvc := external.NewServiceWithFetcher(database, cfg.AppKey, httpFetcher)
	extSvc.BasePath = cfg.AppBasePath

	compRegistry := component.NewRegistry()
	pluginMgr := plugin.NewManager(cfg, database, siteSvc, postSvc, catSvc, tagSvc, mediaSvc, compRegistry, slog.Default())
	if pStore != nil {
		pluginMgr.PkgStore = pStore
		pluginMgr.Cache.SetMaxTTL(5 * time.Minute)
	}
	pluginMgr.BindExternalService(extSvc)
	native.RegisterAll(pluginMgr)
	pluginMgr.BootAll()

	auditSvc := audit.NewService(database)
	return &state.Engine{
		OnAudit: func(rec state.ChangeRecord) {
			if err := auditSvc.Record(rec.Resource, rec.Key, rec.Action, rec.Diff, "", "cli:apply"); err != nil {
				slog.Warn("failed to record cli apply audit entry", "resource", rec.Resource, "key", rec.Key, "err", err)
			}
		},
		DB:            database,
		Config:        cfg,
		Site:          siteSvc,
		Posts:         postSvc,
		Categories:    catSvc,
		Tags:          tagSvc,
		Menus:         menuSvc,
		Slots:         slotSvc,
		ThemeLoader:   themeLoader,
		ThemeSettings: themeSettings,
		Plugins:       pluginMgr,
		External:      extSvc,
	}, nil
}
