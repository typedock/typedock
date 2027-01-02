package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/external"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/media"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/queue"
	"github.com/typedock/typedock/internal/reader"
)

const enabledPluginsOptionKey = "plugins.enabled"

var reservedNativeSlugs = []string{
	"backup",
	"cloud-storage",
	"image-optimizer",
	"import-wordpress",
}

// ReservedNativeSlugs returns the slugs reserved by built-in core modules so third-party
// JS plugins cannot hijack those slugs and legacy entries in plugins.enabled are ignored safely.
func ReservedNativeSlugs() []string {
	out := make([]string, len(reservedNativeSlugs))
	copy(out, reservedNativeSlugs)
	return out
}

// IsReservedNativeSlug reports whether slug is reserved by a built-in core module.
func IsReservedNativeSlug(slug string) bool {
	return slices.Contains(reservedNativeSlugs, strings.TrimSpace(slug))
}

type registeredRoute struct {
	pluginSlug string
	method     string
	subPath    string
	handler    RouteHandler
}

type registeredRedirect struct {
	pluginSlug string
	fn         RedirectResolver
}

// CapabilityHandler handles cross-plugin capability invocations (e.g. "captcha").
type CapabilityHandler func(payload map[string]any) (any, error)

type registeredCapability struct {
	pluginSlug string
	fn         contextPayloadHandler
}

// NativeContext gives bundled Go plugins typed access to core services and plugin registration hooks.
type NativeContext struct {
	Slug       string
	Config     *core.Config
	DB         *db.DB
	Site       *content.SiteService
	Posts      *content.PostService
	Categories *content.CategoryService
	Tags       *content.TagService
	Media      *media.Service
	Manager    *Manager
}

func (nc *NativeContext) RegisterPublicRoute(method, subPath string, h RouteHandler) {
	nc.Manager.addPublicRoute(nc.Slug, method, subPath, h)
}

func (nc *NativeContext) RegisterAdminRoute(method, subPath string, h RouteHandler) {
	nc.Manager.addAdminRoute(nc.Slug, method, subPath, h)
}

func (nc *NativeContext) RegisterAdminMenu(label string) {
	nc.Manager.addAdminMenu(AdminMenuItem{
		PluginSlug: nc.Slug,
		Label:      label,
		Path:       "/admin/plugins/" + nc.Slug,
	})
}

func (nc *NativeContext) RegisterComponent(def *component.Definition) {
	if err := nc.Manager.addComponent(nc.Slug, def); err != nil {
		slog.Warn("native plugin component registration failed", "plugin", nc.Slug, "err", err)
	}
}

func (nc *NativeContext) AddRedirectResolver(fn RedirectResolver) {
	nc.Manager.addRedirectResolver(nc.Slug, fn)
}

func (nc *NativeContext) RegisterCapabilityHandler(capability string, fn CapabilityHandler) {
	nc.Manager.RegisterCapabilityHandler(nc.Slug, capability, fn)
}

func (nc *NativeContext) RegisterSourceProvider(p external.Provider) error {
	return nc.Manager.registerSourceProvider(nc.Slug, p)
}

// ThemeSlotOption describes a slot declared by the currently active theme.
type ThemeSlotOption struct {
	Key   string
	Label string
}

// Manager orchestrates discovery, lifecycle, provides-conflict checks, ZIP installation,
// and runtime dispatch for both goja JS drop-in plugins and native Go modules.
type Manager struct {
	Config         *core.Config
	DB             *db.DB
	Site           *content.SiteService
	Posts          *content.PostService
	Categories     *content.CategoryService
	Tags           *content.TagService
	Media          *media.Service
	Components     *component.Registry
	Slots          *component.SlotService
	Mail           *mail.Service
	External       *external.Service
	Queue          *queue.Queue
	Reader         *reader.Service
	PkgStore       *pkgstore.Store
	ListThemeSlots func() []ThemeSlotOption
	Cache          *Cache
	Logger         *slog.Logger
	SyncInterval   time.Duration

	mu                    sync.RWMutex
	syncMu                sync.Mutex
	slugLocksMu           sync.Mutex
	slugLocks             map[string]*sync.Mutex
	lastPackagesGen       string
	lastSyncCheck         time.Time
	natives               map[string]NativePlugin
	activeJS              map[string]*JSRuntime
	bootedSlugs           map[string]bool
	loadErrors            map[string]string
	publicRoutes          []registeredRoute
	adminRoutes           []registeredRoute
	adminMenus            []AdminMenuItem
	redirects             []registeredRedirect
	pluginCompKeys        map[string][]string
	pluginSourceProviders map[string][]string
	pluginReaderResolvers []string
	capabilities          map[string]registeredCapability
	eventListeners        map[string][]registeredEventListener
	searchSyncMu          sync.Mutex
	searchSyncState       map[string]searchSyncEntry

	// Optional test hooks for deterministic sandbox HTTP/SSRF and post-publish testing.
	httpClientFactory        func(timeout time.Duration) *http.Client
	urlValidator             func(ctx context.Context, rawURL string) error
	afterPublishHook         func(slug string)
	beforeSaveProvenanceHook func(slug string) error
	beforeRemoveDeleteHook   func(slug string)
}

func NewManager(cfg *core.Config, database *db.DB, site *content.SiteService, posts *content.PostService, cats *content.CategoryService, tags *content.TagService, med *media.Service, comps *component.Registry, logger *slog.Logger) *Manager {
	var slotSvc *component.SlotService
	if database != nil {
		slotSvc = component.NewSlotService(database)
	}
	return &Manager{
		Config:                cfg,
		DB:                    database,
		Site:                  site,
		Posts:                 posts,
		Categories:            cats,
		Tags:                  tags,
		Media:                 med,
		Components:            comps,
		Slots:                 slotSvc,
		Cache:                 NewCache(),
		Logger:                logger,
		natives:               make(map[string]NativePlugin),
		activeJS:              make(map[string]*JSRuntime),
		bootedSlugs:           make(map[string]bool),
		loadErrors:            make(map[string]string),
		pluginCompKeys:        make(map[string][]string),
		pluginSourceProviders: make(map[string][]string),
		capabilities:          make(map[string]registeredCapability),
		eventListeners:        make(map[string][]registeredEventListener),
	}
}

// RegisterNative registers a bundled Go native plugin (toggleable ON/OFF via the admin UI).
func (m *Manager) RegisterNative(p NativePlugin) {
	m.mu.Lock()
	defer m.mu.Unlock()
	man := p.Manifest()
	man.Native = true
	m.natives[man.Slug] = p
}

func (m *Manager) usesPackageStore() bool {
	return m != nil && m.Config != nil && m.Config.UsesPackageStore()
}

func (m *Manager) usesObjectMedia() bool {
	return m != nil && m.Config != nil && m.Config.UsesObjectMedia()
}

func (m *Manager) allowsLocalBackup() bool {
	return m == nil || m.Config == nil || m.Config.AllowsLocalBackup()
}

func (m *Manager) hasBundledPlugin(slug string) bool {
	if m == nil || m.Config == nil || m.Config.PluginsDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(m.Config.PluginsDir, slug, "plugin.json"))
	return err == nil
}

// Discover returns manifests of all JS drop-in plugins (bundled + stateless DB overrides) plus all registered Go native plugins.
func (m *Manager) Discover() []*Manifest {
	bySlug := map[string]*Manifest{}

	if m.Config != nil && m.Config.PluginsDir != "" {
		if entries, err := os.ReadDir(m.Config.PluginsDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				man, err := LoadManifest(filepath.Join(m.Config.PluginsDir, e.Name()))
				if err != nil {
					continue
				}
				man.HasBundled = true
				bySlug[man.Slug] = man
			}
		}
	}

	if m.PkgStore != nil {
		if active, err := m.PkgStore.ListActive(context.Background(), pkgstore.KindPlugin); err == nil {
			for _, rel := range active {
				extractedDir, activeRel, extErr := m.PkgStore.EnsureExtracted(context.Background(), pkgstore.KindPlugin, rel.Slug)
				if extErr != nil {
					bySlug[rel.Slug] = &Manifest{
						Slug:        rel.Slug,
						Name:        rel.Slug,
						Version:     rel.Version,
						ContentHash: rel.ContentHash,
						IsOverride:  true,
						HasBundled:  m.hasBundledPlugin(rel.Slug),
						HasPrevious: m.PkgStore.HasPrevious(context.Background(), pkgstore.KindPlugin, rel.Slug),
					}
					continue
				}
				if activeRel != nil && extractedDir != "" {
					if man, loadErr := LoadManifest(extractedDir); loadErr == nil {
						man.ContentHash = activeRel.ContentHash
						man.IsOverride = true
						man.HasBundled = m.hasBundledPlugin(rel.Slug)
						man.HasPrevious = m.PkgStore.HasPrevious(context.Background(), pkgstore.KindPlugin, rel.Slug)
						bySlug[man.Slug] = man
					}
				}
			}
		}
	}

	m.mu.RLock()
	for slug, np := range m.natives {
		man := np.Manifest()
		man.Native = true
		bySlug[slug] = man
	}
	m.mu.RUnlock()

	out := make([]*Manifest, 0, len(bySlug))
	for _, man := range bySlug {
		out = append(out, man)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// EnabledSlugs reads the active plugin slugs from site_options.
func (m *Manager) EnabledSlugs() []string {
	if m.Site == nil {
		return nil
	}
	raw, ok := m.Site.Get(enabledPluginsOptionKey)
	if !ok || raw == nil {
		return nil
	}
	var out []string
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, v...)
	}
	return out
}

func (m *Manager) mutateEnabledSlugsCAS(ctx context.Context, mutate func(current []string) ([]string, bool, error)) error {
	if m.Site == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	const maxAttempts = 12
	for attempt := 0; attempt < maxAttempts; attempt++ {
		m.Site.InvalidateCache()
		raw, existed, err := m.Site.GetRawContext(ctx, enabledPluginsOptionKey)
		if err != nil {
			return fmt.Errorf("read %s: %w", enabledPluginsOptionKey, err)
		}
		var current []string
		if existed && strings.TrimSpace(raw) != "" {
			var decoded any
			if uErr := json.Unmarshal([]byte(raw), &decoded); uErr == nil {
				if arr, ok := decoded.([]any); ok {
					for _, item := range arr {
						if s, ok := item.(string); ok && s != "" {
							current = append(current, s)
						}
					}
				}
			}
		}
		next, changed, err := mutate(current)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if next == nil {
			next = []string{}
		}
		swapped, err := m.Site.CompareAndSwapOption(ctx, enabledPluginsOptionKey, "plugins", raw, existed, next)
		if err != nil {
			return err
		}
		if swapped {
			return nil
		}
	}
	return fmt.Errorf("concurrent updates to %s exceeded retry limit", enabledPluginsOptionKey)
}

// List returns PluginInfo for every discovered plugin with live enabled/error status.
func (m *Manager) List() []PluginInfo {
	manifests := m.Discover()
	enabled := m.EnabledSlugs()

	// Snapshot live runtime state under the read lock, then release before any filesystem inspection.
	m.mu.RLock()
	bootedSlugs := make(map[string]bool, len(m.bootedSlugs))
	for k, v := range m.bootedSlugs {
		bootedSlugs[k] = v
	}
	loadErrors := make(map[string]string, len(m.loadErrors))
	for k, v := range m.loadErrors {
		loadErrors[k] = v
	}
	adminHasRoute := make(map[string]bool, len(m.adminRoutes))
	for _, r := range m.adminRoutes {
		adminHasRoute[r.pluginSlug] = true
	}
	adminHasMenu := make(map[string]bool, len(m.adminMenus))
	for _, menu := range m.adminMenus {
		adminHasMenu[menu.PluginSlug] = true
	}
	publicHasRoute := make(map[string]bool, len(m.publicRoutes))
	for _, r := range m.publicRoutes {
		publicHasRoute[r.pluginSlug] = true
	}
	redirectHasSlug := make(map[string]bool, len(m.redirects))
	for _, rr := range m.redirects {
		redirectHasSlug[rr.pluginSlug] = true
	}
	readerHasSlug := make(map[string]bool, len(m.pluginReaderResolvers))
	for _, s := range m.pluginReaderResolvers {
		readerHasSlug[s] = true
	}
	eventHasSlug := make(map[string]bool)
	for _, listeners := range m.eventListeners {
		for _, l := range listeners {
			eventHasSlug[l.pluginSlug] = true
		}
	}
	liveSourceProviders := make(map[string][]string, len(m.pluginSourceProviders))
	for slug, provs := range m.pluginSourceProviders {
		if len(provs) > 0 {
			liveSourceProviders[slug] = append([]string(nil), provs...)
		}
	}
	liveCompKeys := make(map[string][]string, len(m.pluginCompKeys))
	for slug, comps := range m.pluginCompKeys {
		if len(comps) > 0 {
			liveCompKeys[slug] = append([]string(nil), comps...)
		}
	}
	m.mu.RUnlock()

	out := make([]PluginInfo, 0, len(manifests))
	allowBackup := m.allowsLocalBackup()
	objMedia := m.usesObjectMedia()
	modeName := "standard"
	if m.Config != nil {
		modeName = string(m.Config.EffectiveMode())
	}
	for _, man := range manifests {
		isEnabled := slices.Contains(enabled, man.Slug)
		disabledReason := ""
		if !allowBackup && man.Slug == "backup" {
			isEnabled = false
			disabledReason = fmt.Sprintf("Backup & Export is disabled in %s mode (use external database snapshots and object storage retention).", modeName)
		} else if objMedia && man.Slug == "cloud-storage" {
			disabledReason = fmt.Sprintf("Object storage is managed via TYPEDOCK_MEDIA_URI in %s mode.", modeName)
		}
		loadErr := loadErrors[man.Slug]

		var caps PluginCapabilities
		if isEnabled && bootedSlugs[man.Slug] && loadErr == "" {
			// Prefer exact live runtime registrations for successfully booted plugins so
			// conditional or commented-out calls in JS never overstate active capabilities.
			if len(man.ReaderScopes) > 0 || readerHasSlug[man.Slug] {
				caps.HasReaderAuth = true
			}
			if provs := uniqueSortedStrings(liveSourceProviders[man.Slug]); len(provs) > 0 {
				caps.HasSource = true
				caps.SourceProviders = provs
			}
			if comps := uniqueSortedStrings(liveCompKeys[man.Slug]); len(comps) > 0 {
				caps.HasBlocks = true
				caps.Components = comps
			}
			if redirectHasSlug[man.Slug] {
				caps.HasRedirect = true
			}
			if publicHasRoute[man.Slug] {
				caps.HasPublicRoute = true
			}
			if adminHasRoute[man.Slug] || adminHasMenu[man.Slug] {
				caps.HasAdminUI = true
			}
			if eventHasSlug[man.Slug] {
				caps.HasEventHooks = true
			}
		} else {
			caps = InspectManifestCapabilities(man)
		}

		info := PluginInfo{
			Manifest:                man,
			Enabled:                 isEnabled,
			LoadError:               loadErr,
			StatelessDisabledReason: disabledReason,
			Capabilities:            caps,
		}
		if info.Enabled && adminHasRoute[man.Slug] {
			info.AdminEntry = "/admin/plugins/" + man.Slug
		}
		out = append(out, info)
	}
	return out
}

// BootAll initializes all enabled plugins (called at startup and after enable/disable).
func (m *Manager) BootAll() {
	m.resetRuntimeState()
	if m.Site != nil {
		m.mu.Lock()
		m.lastPackagesGen = m.Site.SyncGen("packages")
		m.lastSyncCheck = time.Now()
		m.mu.Unlock()
	}
	enabled := m.EnabledSlugs()
	manifests := map[string]*Manifest{}
	for _, man := range m.Discover() {
		manifests[man.Slug] = man
	}

	allowBackup := m.allowsLocalBackup()
	claimedProvides := map[string]string{}
	for _, slug := range enabled {
		if !allowBackup && slug == "backup" {
			// Do not boot Backup & Export or register backup:scheduled in managed/stateless mode;
			// preserve existing DB configuration and history untouched.
			continue
		}
		if IsReservedNativeSlug(slug) {
			if _, isRegisteredNative := manifests[slug]; !isRegisteredNative {
				// Legacy core module slugs left in plugins.enabled are now built-in core features;
				// ignore silently without recording load errors.
				continue
			}
		}
		if m.PkgStore != nil {
			if activeRel, relErr := m.PkgStore.GetActive(context.Background(), pkgstore.KindPlugin, slug); relErr == nil && activeRel != nil {
				extractedDir, _, extErr := m.PkgStore.EnsureExtracted(context.Background(), pkgstore.KindPlugin, slug)
				if extErr != nil {
					m.setLoadError(slug, "failed to restore plugin release: "+extErr.Error())
					if m.Logger != nil {
						m.Logger.Error("failed to restore plugin release", "plugin", slug, "err", extErr)
					}
					continue
				}
				if extractedDir != "" {
					man, loadErr := LoadManifest(extractedDir)
					if loadErr != nil {
						m.setLoadError(slug, "failed to load restored plugin manifest: "+loadErr.Error())
						continue
					}
					man.ContentHash = activeRel.ContentHash
					man.IsOverride = true
					manifests[slug] = man
				}
			}
		}
		man, ok := manifests[slug]
		if !ok {
			m.setLoadError(slug, "enabled plugin manifest not found")
			if m.Logger != nil {
				m.Logger.Error("enabled plugin manifest not found", "plugin", slug)
			}
			continue
		}
		// Enforce provides collision detection even at boot time
		conflict := ""
		for _, cap := range man.Provides {
			if owner, exists := claimedProvides[cap]; exists {
				conflict = fmt.Sprintf("capability %q already provided by %q", cap, owner)
				break
			}
		}
		if conflict != "" {
			m.setLoadError(slug, conflict)
			continue
		}
		if err := m.bootOne(man); err != nil {
			m.unregisterPluginSourceProviders(slug)
			m.setLoadError(slug, err.Error())
			if m.Logger != nil {
				m.Logger.Error("failed to boot plugin", "plugin", slug, "err", err)
			}
			continue
		}
		m.mu.Lock()
		if m.bootedSlugs == nil {
			m.bootedSlugs = make(map[string]bool)
		}
		m.bootedSlugs[slug] = true
		m.mu.Unlock()
		for _, cap := range man.Provides {
			claimedProvides[cap] = slug
		}
	}
	m.registerCoreReaderListeners()
}

// CheckReadiness verifies that all enabled plugins (and their active pkgstore overrides)
// are booted and restored without errors. It relies on in-memory state and local WorkDir
// extraction cache without scanning remote object storage.
func (m *Manager) CheckReadiness(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	enabled := m.EnabledSlugs()
	allowBackup := m.allowsLocalBackup()
	m.mu.RLock()
	loadErrs := make(map[string]string, len(m.loadErrors))
	for k, v := range m.loadErrors {
		loadErrs[k] = v
	}
	booted := make(map[string]bool, len(m.bootedSlugs))
	for k, v := range m.bootedSlugs {
		booted[k] = v
	}
	registeredNatives := make(map[string]bool, len(m.natives))
	for k := range m.natives {
		registeredNatives[k] = true
	}
	m.mu.RUnlock()

	for _, slug := range enabled {
		if !allowBackup && slug == "backup" {
			continue
		}
		if IsReservedNativeSlug(slug) && !registeredNatives[slug] {
			continue
		}
		if msg := loadErrs[slug]; msg != "" {
			return fmt.Errorf("enabled plugin %q failed to load: %s", slug, msg)
		}
		if !booted[slug] {
			return fmt.Errorf("enabled plugin %q is not booted", slug)
		}
		if m.PkgStore != nil {
			dir, rel, err := m.PkgStore.EnsureExtracted(ctx, pkgstore.KindPlugin, slug)
			if err != nil {
				return fmt.Errorf("restore active plugin %q: %w", slug, err)
			}
			if rel != nil && dir != "" {
				if _, err := LoadManifest(dir); err != nil {
					return fmt.Errorf("load restored plugin %q manifest: %w", slug, err)
				}
			}
		}
	}
	return nil
}

// SyncPackagesIfNeeded checks cross-instance sync.packages_gen and reloads plugins when changed.
// When force is true (e.g. admin or preview request), bypasses the local check interval.
func (m *Manager) SyncPackagesIfNeeded(force bool) bool {
	if m == nil || m.Site == nil || !m.usesPackageStore() {
		return false
	}
	interval := m.SyncInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	m.mu.RLock()
	lastCheck := m.lastSyncCheck
	m.mu.RUnlock()

	if !force && time.Since(lastCheck) < interval {
		return false
	}

	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	m.mu.RLock()
	lastGen := m.lastPackagesGen
	lastCheck = m.lastSyncCheck
	m.mu.RUnlock()
	if !force && time.Since(lastCheck) < interval {
		return false
	}

	curGen := m.Site.SyncGenFresh("packages")
	if curGen == lastGen {
		m.mu.Lock()
		m.lastSyncCheck = time.Now()
		m.mu.Unlock()
		return false
	}
	m.Site.InvalidateCache()
	if m.PkgStore != nil {
		m.PkgStore.InvalidateMetaCache()
	}
	m.BootAll()
	return true
}

func (m *Manager) resetRuntimeState() {
	m.mu.Lock()
	var compKeys []string
	for _, keys := range m.pluginCompKeys {
		compKeys = append(compKeys, keys...)
	}
	sourceProvidersByOwner := make(map[string][]string, len(m.pluginSourceProviders))
	for slug, keys := range m.pluginSourceProviders {
		cp := make([]string, len(keys))
		copy(cp, keys)
		sourceProvidersByOwner[slug] = cp
	}
	for _, np := range m.natives {
		_ = np.Shutdown()
	}
	m.activeJS = make(map[string]*JSRuntime)
	m.bootedSlugs = make(map[string]bool)
	m.loadErrors = make(map[string]string)
	m.publicRoutes = nil
	m.adminRoutes = nil
	m.adminMenus = nil
	m.redirects = nil
	m.pluginCompKeys = make(map[string][]string)
	readerResolvers := append([]string(nil), m.pluginReaderResolvers...)
	m.pluginSourceProviders = make(map[string][]string)
	m.pluginReaderResolvers = nil
	m.capabilities = make(map[string]registeredCapability)
	m.eventListeners = make(map[string][]registeredEventListener)
	m.mu.Unlock()

	if m.Components != nil {
		for _, k := range compKeys {
			m.Components.Unregister(k)
		}
	}
	if m.External != nil {
		for slug, keys := range sourceProvidersByOwner {
			for _, k := range keys {
				_ = m.External.UnregisterProvider(slug, k)
			}
		}
	}
	if m.Reader != nil {
		for _, slug := range readerResolvers {
			m.Reader.UnregisterResolversForPlugin(slug)
		}
	}
}

func (m *Manager) setLoadError(slug, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadErrors[slug] = msg
}

func (m *Manager) bootOne(man *Manifest) error {
	if man.Native {
		m.mu.RLock()
		np := m.natives[man.Slug]
		m.mu.RUnlock()
		if np == nil {
			return fmt.Errorf("native plugin %q not registered", man.Slug)
		}
		return np.Init(&NativeContext{
			Slug:       man.Slug,
			Config:     m.Config,
			DB:         m.DB,
			Site:       m.Site,
			Posts:      m.Posts,
			Categories: m.Categories,
			Tags:       m.Tags,
			Media:      m.Media,
			Manager:    m,
		})
	}
	rt := newJSRuntime(man, m, DefaultJSTimeout)
	if err := rt.Load(); err != nil {
		return err
	}
	m.mu.Lock()
	m.activeJS[man.Slug] = rt
	m.mu.Unlock()
	return nil
}

// Enable checks provides collisions, persists the plugin as enabled, and reloads active plugins.
func (m *Manager) Enable(slug string) error {
	if !m.allowsLocalBackup() && slug == "backup" {
		return fmt.Errorf("backup plugin is disabled in %s mode; use external database backups and object storage protection", m.Config.EffectiveMode())
	}
	ctx := context.Background()
	unlock, err := m.acquirePluginSlugLock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()

	manifests := map[string]*Manifest{}
	for _, man := range m.Discover() {
		manifests[man.Slug] = man
	}
	target, ok := manifests[slug]
	if !ok {
		return fmt.Errorf("plugin %q not found", slug)
	}

	if err := m.mutateEnabledSlugsCAS(ctx, func(enabled []string) ([]string, bool, error) {
		if slices.Contains(enabled, slug) {
			return enabled, false, nil
		}
		// Check `provides` collisions against currently enabled plugins.
		for _, activeSlug := range enabled {
			if activeMan, exists := manifests[activeSlug]; exists {
				for _, cap := range target.Provides {
					if slices.Contains(activeMan.Provides, cap) {
						return nil, false, fmt.Errorf("%w: %q is already provided by %q", ErrProvidesConflict, cap, activeSlug)
					}
				}
			}
		}
		return append(enabled, slug), true, nil
	}); err != nil {
		return err
	}
	if m.Site != nil && m.usesPackageStore() {
		m.Site.BumpSyncGen("packages")
	}
	m.BootAll()

	m.mu.RLock()
	loadErr := m.loadErrors[slug]
	m.mu.RUnlock()
	if loadErr != "" {
		return fmt.Errorf("plugin %q enabled with load error: %s", slug, loadErr)
	}
	return nil
}

// Disable disables a plugin and reloads active plugins.
func (m *Manager) Disable(slug string) error {
	ctx := context.Background()
	unlock, err := m.acquirePluginSlugLock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()

	if err := m.mutateEnabledSlugsCAS(ctx, func(enabled []string) ([]string, bool, error) {
		next := make([]string, 0, len(enabled))
		removed := false
		for _, s := range enabled {
			if s == slug {
				removed = true
				continue
			}
			next = append(next, s)
		}
		return next, removed, nil
	}); err != nil {
		return err
	}
	if m.Site != nil && m.usesPackageStore() {
		m.Site.BumpSyncGen("packages")
	}
	m.BootAll()
	return nil
}

// IsEnabled checks if a plugin is currently enabled.
func (m *Manager) IsEnabled(slug string) bool {
	return slices.Contains(m.EnabledSlugs(), slug)
}

// RegisterCapabilityHandler binds a named capability (e.g. "captcha") to a handler for cross-plugin dispatch.
func (m *Manager) RegisterCapabilityHandler(slug, capability string, fn CapabilityHandler) {
	if fn == nil {
		return
	}
	if err := m.registerCapabilityHandlerContext(slug, capability, func(_ context.Context, payload map[string]any) (any, error) {
		return fn(payload)
	}); err != nil {
		slog.Warn("plugin capability registration failed", "plugin", slug, "capability", capability, "err", err)
	}
}

func (m *Manager) registerCapabilityHandlerContext(slug, capability string, fn contextPayloadHandler) error {
	capability = strings.TrimSpace(capability)
	if capability == "" || fn == nil {
		return errors.New("capability name and handler are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, exists := m.capabilities[capability]; exists && existing.pluginSlug != "" && existing.pluginSlug != slug {
		return fmt.Errorf("%w: capability %q is already owned by %q", ErrProvidesConflict, capability, existing.pluginSlug)
	}
	m.capabilities[capability] = registeredCapability{pluginSlug: slug, fn: fn}
	return nil
}

// HasCapability reports whether an active plugin has registered a handler for the named capability.
func (m *Manager) HasCapability(capability string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.capabilities[strings.TrimSpace(capability)]
	return ok
}

// CapabilityOwner returns the plugin slug and display name currently owning the named capability.
func (m *Manager) CapabilityOwner(capability string) (slug string, name string, ok bool) {
	m.mu.RLock()
	entry, exists := m.capabilities[strings.TrimSpace(capability)]
	m.mu.RUnlock()
	if !exists || entry.fn == nil {
		return "", "", false
	}
	slug = entry.pluginSlug
	name = slug
	if man := m.ManifestBySlug(slug); man != nil && man.Name != "" {
		name = man.Name
	}
	return slug, name, true
}

// BindMailProvider wires the plugin capability bus ("mail") to the core mail.Service
// so any enabled plugin providing "mail" transparently handles outbound mail delivery.
func (m *Manager) BindMailProvider(mailSvc *mail.Service) {
	if m == nil || mailSvc == nil {
		return
	}
	m.Mail = mailSvc
	mailSvc.ProviderInfo = func() (string, string, bool) {
		return m.CapabilityOwner("mail")
	}
	sendViaProvider := func(ctx context.Context, st mail.Settings, msg mail.Message) error {
		toList := make([]any, len(msg.To))
		for i, addr := range msg.To {
			toList[i] = addr
		}
		payload := map[string]any{
			"action":     "send",
			"from_email": st.FromEmail,
			"from_name":  st.FromName,
			"to":         toList,
			"reply_to":   msg.ReplyTo,
			"subject":    msg.Subject,
			"body":       msg.Body,
		}
		res, err := m.callCapabilityContext(ctx, "", "mail", payload)
		if err != nil {
			return err
		}
		if resMap, ok := res.(map[string]any); ok {
			if okVal, exists := resMap["ok"]; exists {
				if b, isBool := okVal.(bool); isBool && !b {
					errMsg := strings.TrimSpace(fmt.Sprint(resMap["error"]))
					if errMsg == "" || errMsg == "<nil>" {
						errMsg = "mail provider plugin returned ok=false"
					}
					return errors.New(errMsg)
				}
			}
			if errVal, exists := resMap["error"]; exists && errVal != nil {
				errMsg := strings.TrimSpace(fmt.Sprint(errVal))
				if errMsg != "" && errMsg != "<nil>" {
					return errors.New(errMsg)
				}
			}
		}
		return nil
	}
	mailSvc.ProviderSendContext = sendViaProvider
	mailSvc.ProviderSend = func(st mail.Settings, msg mail.Message) error {
		return sendViaProvider(context.Background(), st, msg)
	}
}

// BindExternalService wires external.Service into the plugin manager so plugins
// can register custom External Source providers via ctx.registerSourceProvider().
func (m *Manager) BindExternalService(extSvc *external.Service) {
	if m == nil {
		return
	}
	m.External = extSvc
}

func (m *Manager) registerSourceProvider(pluginSlug string, p external.Provider) error {
	pluginSlug = strings.TrimSpace(pluginSlug)
	if pluginSlug == "" {
		return errors.New("plugin slug is required to register a source provider")
	}
	if p == nil {
		return errors.New("source provider is nil")
	}
	key := strings.TrimSpace(p.Info().Key)
	if key == "" {
		return errors.New("source provider key is required")
	}

	m.mu.Lock()
	for owner, keys := range m.pluginSourceProviders {
		for _, existingKey := range keys {
			if existingKey == key {
				m.mu.Unlock()
				return fmt.Errorf("source provider %q is already registered by plugin %q", key, owner)
			}
		}
	}
	m.mu.Unlock()

	if m.External != nil {
		if err := m.External.RegisterPluginProvider(pluginSlug, p); err != nil {
			return err
		}
	}
	m.mu.Lock()
	if m.pluginSourceProviders == nil {
		m.pluginSourceProviders = make(map[string][]string)
	}
	m.pluginSourceProviders[pluginSlug] = append(m.pluginSourceProviders[pluginSlug], key)
	m.mu.Unlock()
	return nil
}

func (m *Manager) unregisterPluginSourceProviders(pluginSlug string) {
	pluginSlug = strings.TrimSpace(pluginSlug)
	if pluginSlug == "" {
		return
	}
	m.mu.Lock()
	keys := m.pluginSourceProviders[pluginSlug]
	delete(m.pluginSourceProviders, pluginSlug)
	m.mu.Unlock()
	if m.External != nil {
		for _, k := range keys {
			_ = m.External.UnregisterProvider(pluginSlug, k)
		}
	}
}

// CallCapability invokes the registered handler for the named capability.
func (m *Manager) CallCapability(capability string, payload map[string]any) (any, error) {
	return m.callCapabilityContext(context.Background(), "", capability, payload)
}

// CallCapabilityContext invokes a capability with a caller context (e.g. search request).
func (m *Manager) CallCapabilityContext(ctx context.Context, capability string, payload map[string]any) (any, error) {
	return m.callCapabilityContext(ctx, "", capability, payload)
}

func (m *Manager) callCapabilityContext(ctx context.Context, callerSlug, capability string, payload map[string]any) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = withActivePlugin(ctx, callerSlug)
	capability = strings.TrimSpace(capability)
	m.mu.RLock()
	entry, ok := m.capabilities[capability]
	m.mu.RUnlock()
	if !ok || entry.fn == nil {
		return nil, fmt.Errorf("capability %q is not registered", capability)
	}
	if entry.pluginSlug != "" && isPluginActiveInContext(ctx, entry.pluginSlug) {
		return nil, fmt.Errorf("plugin %q cannot be re-entrantly invoked for capability %q", entry.pluginSlug, capability)
	}
	if capability == translatorCapability {
		return callTranslator(ctx, entry.fn, payload)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	return entry.fn(ctx, payload)
}

// AdminMenu returns sidebar menu items registered by enabled plugins.
func (m *Manager) AdminMenu() []AdminMenuItem {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AdminMenuItem, len(m.adminMenus))
	copy(out, m.adminMenus)
	return out
}

// ManifestBySlug returns a discovered manifest by slug.
func (m *Manager) ManifestBySlug(slug string) *Manifest {
	for _, man := range m.Discover() {
		if man.Slug == slug {
			return man
		}
	}
	return nil
}

// --- Registration helpers ---

func (m *Manager) addPublicRoute(slug, method, subPath string, h RouteHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publicRoutes = append(m.publicRoutes, registeredRoute{
		pluginSlug: slug,
		method:     strings.ToUpper(strings.TrimSpace(method)),
		subPath:    normalizeSubPath(subPath),
		handler:    h,
	})
}

func (m *Manager) addAdminRoute(slug, method, subPath string, h RouteHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adminRoutes = append(m.adminRoutes, registeredRoute{
		pluginSlug: slug,
		method:     strings.ToUpper(strings.TrimSpace(method)),
		subPath:    normalizeSubPath(subPath),
		handler:    h,
	})
}

func (m *Manager) addAdminMenu(item AdminMenuItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.adminMenus {
		if existing.PluginSlug == item.PluginSlug && existing.Path == item.Path {
			return
		}
	}
	m.adminMenus = append(m.adminMenus, item)
}

func (m *Manager) addComponent(slug string, def *component.Definition) error {
	if def == nil || strings.TrimSpace(def.Type) == "" {
		return errors.New("component type is required")
	}
	if m.Components != nil {
		if existing := m.Components.Get(def.Type); existing != nil && !m.ownsComponent(slug, def.Type) {
			return fmt.Errorf("plugin %q cannot overwrite existing component %q", slug, def.Type)
		}
		m.Components.Register(def)
	}
	m.mu.Lock()
	if !slices.Contains(m.pluginCompKeys[slug], def.Type) {
		m.pluginCompKeys[slug] = append(m.pluginCompKeys[slug], def.Type)
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) addRedirectResolver(slug string, fn RedirectResolver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.redirects = append(m.redirects, registeredRedirect{pluginSlug: slug, fn: fn})
}

func normalizeSubPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimRight(p, "/")
}

// --- HTTP Dispatch & Redirect Middleware ---

func isRedirectBypassPath(p string) bool {
	return strings.HasPrefix(p, "/admin") ||
		strings.HasPrefix(p, "/api/") ||
		strings.HasPrefix(p, "/themes/") ||
		strings.HasPrefix(p, "/uploads/") ||
		p == "/healthz" ||
		p == "/favicon.ico" ||
		p == "/favicon.svg"
}

// RedirectMiddleware checks registered plugin redirect resolvers on public GET/HEAD requests.
func (m *Manager) RedirectMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isRedirectBypassPath(r.URL.Path) {
				m.mu.RLock()
				if len(m.redirects) == 0 {
					m.mu.RUnlock()
					next.ServeHTTP(w, r)
					return
				}
				resolvers := make([]registeredRedirect, len(m.redirects))
				copy(resolvers, m.redirects)
				m.mu.RUnlock()

				publicRequest := r
				if locale := i18n.Locale(r.Context()); locale != "" && m.Site != nil {
					defaultLocale := m.Site.Info().Language
					if locale != defaultLocale {
						publicRequest = r.Clone(r.Context())
						publicRequest.URL.Path = content.LocalizedPath(r.URL.Path, locale, defaultLocale)
						if r.URL.RawPath != "" {
							publicRequest.URL.RawPath = content.LocalizedPath(r.URL.RawPath, locale, defaultLocale)
						}
					}
				}

				for _, res := range resolvers {
					if match := res.fn(publicRequest.URL.Path, publicRequest); match != nil && match.Target != "" {
						target := match.Target
						if strings.HasPrefix(target, "/") {
							target = core.URL(r.Context(), target)
						}
						http.Redirect(w, r, target, match.Status)
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// HandlePublicRoute dispatches requests under /plugins/{slug}/{sub...}.
func (m *Manager) HandlePublicRoute(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/plugins/")
	parts := strings.SplitN(trimmed, "/", 2)
	slug := parts[0]
	sub := "/"
	if len(parts) == 2 && parts[1] != "" {
		sub = normalizeSubPath(parts[1])
	}
	if h := m.matchRoute(false, slug, r.Method, sub); h != nil {
		h(w, r)
		return
	}
	http.NotFound(w, r)
}

// HandleAdminFrame dispatches requests under /admin/plugins/{slug}/_frame/{sub...}.
func (m *Manager) HandleAdminFrame(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/admin/plugins/")
	parts := strings.SplitN(trimmed, "/_frame", 2)
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	slug := strings.Trim(parts[0], "/")
	sub := normalizeSubPath(parts[1])

	if h := m.matchRoute(true, slug, r.Method, sub); h != nil {
		// Apply plugin-declared admin CSP (or safe iframe default) before handler executes.
		csp := "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; frame-ancestors 'self'"
		if man := m.ManifestBySlug(slug); man != nil && man.AdminCSP != "" {
			csp = man.AdminCSP
		}
		w.Header().Set("Content-Security-Policy", csp)
		h(w, r)
		return
	}
	http.NotFound(w, r)
}

func (m *Manager) matchRoute(isAdmin bool, slug, method, sub string) RouteHandler {
	m.mu.RLock()
	defer m.mu.RUnlock()
	routes := m.publicRoutes
	if isAdmin {
		routes = m.adminRoutes
	}
	for _, rt := range routes {
		if rt.pluginSlug == slug && (rt.method == method || rt.method == "ANY" || rt.method == "*") && rt.subPath == sub {
			return rt.handler
		}
	}
	return nil
}

// --- ZIP Plugin Installer ---

// ErrPluginConflict is returned when a new-only plugin install encounters an existing slug,
// directory/symlink entry, active pkgstore release, reserved native module, or enabled setting.
var ErrPluginConflict = errors.New("plugin already exists")

// PostPublishError reports a failure after a stateless plugin release was already published to
// pkgstore (object storage + active DB release). Callers must not delete the active release or
// fall back to local disk.
type PostPublishError struct {
	Slug    string
	Version string
	Stage   string
	Err     error
}

func (e *PostPublishError) Error() string {
	if e == nil {
		return ""
	}
	ver := strings.TrimSpace(e.Version)
	if ver == "" {
		ver = "unknown"
	}
	return fmt.Sprintf(
		"plugin %q (%s) was published to pkgstore as active, but %s failed (%v); verify work directory permissions, DB, and object storage, or run `-cli packages rebuild -kind plugin -slug %s`",
		e.Slug, ver, e.Stage, e.Err, e.Slug,
	)
}

func (e *PostPublishError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// InstallZip validates and installs a plugin ZIP archive using the shared safe ZIP validator.
// In stateless mode, publishes 3-tier artifacts (source.zip + assets in object storage, runtime.zip in DB).
// In traditional mode, installs atomically into PluginsDir.
func (m *Manager) InstallZip(r io.ReaderAt, size int64) (*Manifest, error) {
	if size <= 0 {
		return nil, fmt.Errorf("empty zip archive")
	}
	if size > pkgstore.MaxZipBytes {
		return nil, fmt.Errorf("plugin archive exceeds maximum size of %d bytes", pkgstore.MaxZipBytes)
	}
	rawZip := make([]byte, size)
	if _, err := io.ReadFull(io.NewSectionReader(r, 0, size), rawZip); err != nil {
		return nil, fmt.Errorf("read plugin zip: %w", err)
	}
	return m.InstallZipBytes(rawZip, "")
}

// InstallZipBytes validates and installs a plugin ZIP archive from raw bytes.
// Existing installations with the same slug are replaced (used by admin uploads).
func (m *Manager) InstallZipBytes(rawZip []byte, createdBy string) (*Manifest, error) {
	files, man, err := validatePluginZipArchive(rawZip)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	_, isNative := m.natives[man.Slug]
	m.mu.RUnlock()
	if isNative || IsReservedNativeSlug(man.Slug) {
		return nil, fmt.Errorf("%w: slug %q is reserved by a built-in core module", ErrPluginConflict, man.Slug)
	}

	ctx := context.Background()
	unlock, err := m.acquirePluginSlugLock(ctx, man.Slug)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if m.PkgStore != nil {
		rel, err := m.PkgStore.Publish(ctx, pkgstore.PublishInput{
			Kind:      pkgstore.KindPlugin,
			Slug:      man.Slug,
			Version:   man.Version,
			SourceZip: rawZip,
			Files:     files,
			CreatedBy: createdBy,
		})
		if err != nil {
			return nil, err
		}
		if m.afterPublishHook != nil {
			m.afterPublishHook(man.Slug)
		}
		extractedDir, _, err := m.PkgStore.EnsureExtracted(ctx, pkgstore.KindPlugin, man.Slug)
		if err != nil {
			return nil, &PostPublishError{
				Slug:    man.Slug,
				Version: rel.Version,
				Stage:   "extracting runtime bundle",
				Err:     err,
			}
		}
		loaded, err := LoadManifest(extractedDir)
		if err != nil {
			return nil, &PostPublishError{
				Slug:    man.Slug,
				Version: rel.Version,
				Stage:   "loading extracted manifest",
				Err:     err,
			}
		}
		loaded.ContentHash = rel.ContentHash
		loaded.IsOverride = true
		loaded.HasBundled = m.hasBundledPlugin(man.Slug)
		loaded.HasPrevious = m.PkgStore.HasPrevious(ctx, pkgstore.KindPlugin, man.Slug)
		m.recordManualOriginBestEffort(loaded.Slug, loaded.Version, createdBy)
		if m.Site != nil {
			m.Site.BumpSyncGen("packages")
		}
		if m.IsEnabled(man.Slug) {
			m.BootAll()
		}
		return loaded, nil
	}

	if m.Config == nil || strings.TrimSpace(m.Config.PluginsDir) == "" {
		return nil, errors.New("plugins directory is not configured")
	}
	if err := pkgstore.InstallToFilesystemAtomic(files, m.Config.PluginsDir, man.Slug); err != nil {
		return nil, err
	}
	targetDir := filepath.Join(m.Config.PluginsDir, man.Slug)
	loaded, err := LoadManifest(targetDir)
	if err != nil {
		return nil, err
	}
	m.recordManualOriginBestEffort(loaded.Slug, loaded.Version, createdBy)
	if m.IsEnabled(man.Slug) {
		m.BootAll()
	}
	return loaded, nil
}

// InstallNewZipBytes validates and installs a plugin ZIP archive only if the plugin slug does not
// already exist (bundled/local filesystem, active pkgstore release, reserved native module, or
// plugins.enabled option). It never enables or boots the plugin, and records local CLI provenance.
func (m *Manager) InstallNewZipBytes(rawZip []byte, createdBy string) (*Manifest, error) {
	res, err := m.InstallVerifiedPlugin(context.Background(), InstallRequest{
		RawZip:    rawZip,
		Mode:      InstallModeNew,
		Origin:    OriginLocalCLI,
		CreatedBy: createdBy,
	})
	if err != nil {
		return nil, err
	}
	return res.Manifest, nil
}

func (m *Manager) checkNewPluginInstallConflict(slug string) error {
	m.mu.RLock()
	_, isNative := m.natives[slug]
	m.mu.RUnlock()
	if isNative || IsReservedNativeSlug(slug) {
		return fmt.Errorf("%w: slug %q is reserved by a built-in core module", ErrPluginConflict, slug)
	}

	if m.Config != nil && strings.TrimSpace(m.Config.PluginsDir) != "" {
		targetPath := filepath.Join(m.Config.PluginsDir, slug)
		if _, err := os.Lstat(targetPath); err == nil {
			return fmt.Errorf("%w: plugin %q already exists in plugins directory", ErrPluginConflict, slug)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check existing plugin path for %q: %w", slug, err)
		}
	} else if m.PkgStore == nil {
		return errors.New("plugins directory is not configured")
	}

	if m.PkgStore != nil {
		activeRel, err := m.PkgStore.GetActive(context.Background(), pkgstore.KindPlugin, slug)
		if err != nil {
			return fmt.Errorf("check active package release for %q: %w", slug, err)
		}
		if activeRel != nil {
			return fmt.Errorf("%w: plugin %q already has an active pkgstore release (version %s)", ErrPluginConflict, slug, activeRel.Version)
		}
	}

	if m.Site == nil {
		return errors.New("site service is not configured")
	}
	enabledSlugs, err := m.enabledSlugsStrict()
	if err != nil {
		return fmt.Errorf("read %s option: %w", enabledPluginsOptionKey, err)
	}
	if slices.Contains(enabledSlugs, slug) {
		return fmt.Errorf("%w: plugin %q is still listed in %s", ErrPluginConflict, slug, enabledPluginsOptionKey)
	}
	return nil
}

func (m *Manager) enabledSlugsStrict() ([]string, error) {
	m.Site.InvalidateCache()
	raw, ok, err := m.Site.GetRawContext(context.Background(), enabledPluginsOptionKey)
	if err != nil {
		return nil, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, fmt.Errorf("parse %s: %w", enabledPluginsOptionKey, err)
	}
	if decoded == nil {
		return nil, nil
	}
	items, ok := decoded.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected %s format", enabledPluginsOptionKey)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected non-string entry in %s", enabledPluginsOptionKey)
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// RollbackPlugin reverts a pkgstore plugin release to its previous version.
func (m *Manager) RollbackPlugin(slug string) (*Manifest, error) {
	if m.PkgStore == nil {
		return nil, fmt.Errorf("plugin release rollback is only available in managed and stateless modes")
	}
	ctx := context.Background()
	unlock, err := m.acquirePluginSlugLock(ctx, slug)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if _, err := m.PkgStore.RollbackToPrevious(ctx, pkgstore.KindPlugin, slug); err != nil {
		return nil, err
	}
	if m.Site != nil {
		m.Site.BumpSyncGen("packages")
	}
	m.BootAll()
	return m.ManifestBySlug(slug), nil
}

// RestoreBundledPlugin deactivates pkgstore overrides for slug so the bundled image plugin is used.
func (m *Manager) RestoreBundledPlugin(slug string) (*Manifest, error) {
	if m.PkgStore == nil {
		return nil, fmt.Errorf("bundled plugin restore is only available in managed and stateless modes")
	}
	ctx := context.Background()
	unlock, err := m.acquirePluginSlugLock(ctx, slug)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if !m.hasBundledPlugin(slug) {
		return nil, fmt.Errorf("plugin %q has no bundled image version to restore", slug)
	}
	if err := m.PkgStore.RestoreBundled(ctx, pkgstore.KindPlugin, slug); err != nil {
		return nil, err
	}
	if m.Site != nil {
		m.Site.BumpSyncGen("packages")
	}
	m.BootAll()
	return m.ManifestBySlug(slug), nil
}

// ownsComponent reports whether pluginSlug registered compType.
func (m *Manager) ownsComponent(pluginSlug, compType string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, k := range m.pluginCompKeys[pluginSlug] {
		if k == compType {
			return true
		}
	}
	return false
}
