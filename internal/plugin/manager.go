package plugin

import (
	"archive/zip"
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
	"github.com/typedock/typedock/internal/queue"
	"github.com/typedock/typedock/internal/reader"
)

const enabledPluginsOptionKey = "plugins.enabled"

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
	ListThemeSlots func() []ThemeSlotOption
	Cache          *Cache
	Logger         *slog.Logger

	mu                    sync.RWMutex
	natives               map[string]NativePlugin
	activeJS              map[string]*JSRuntime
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

	// Optional test hooks for deterministic sandbox HTTP/SSRF testing.
	httpClientFactory func(timeout time.Duration) *http.Client
	urlValidator      func(ctx context.Context, rawURL string) error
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

// Discover returns manifests of all JS drop-in plugins on disk plus all registered Go native plugins.
func (m *Manager) Discover() []*Manifest {
	bySlug := map[string]*Manifest{}

	if m.Config != nil && m.Config.PluginsDir != "" {
		if entries, err := os.ReadDir(m.Config.PluginsDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				man, err := LoadManifest(filepath.Join(m.Config.PluginsDir, e.Name()))
				if err != nil {
					continue
				}
				bySlug[man.Slug] = man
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

func (m *Manager) saveEnabledSlugs(slugs []string) error {
	if m.Site == nil {
		return nil
	}
	return m.Site.Set(enabledPluginsOptionKey, slugs, "plugins")
}

// List returns PluginInfo for every discovered plugin with live enabled/error status.
func (m *Manager) List() []PluginInfo {
	manifests := m.Discover()
	enabled := m.EnabledSlugs()

	m.mu.RLock()
	defer m.mu.RUnlock()

	adminHasRoute := map[string]bool{}
	for _, r := range m.adminRoutes {
		adminHasRoute[r.pluginSlug] = true
	}

	out := make([]PluginInfo, 0, len(manifests))
	for _, man := range manifests {
		info := PluginInfo{
			Manifest:  man,
			Enabled:   slices.Contains(enabled, man.Slug),
			LoadError: m.loadErrors[man.Slug],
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
	enabled := m.EnabledSlugs()
	manifests := map[string]*Manifest{}
	for _, man := range m.Discover() {
		manifests[man.Slug] = man
	}

	claimedProvides := map[string]string{}
	for _, slug := range enabled {
		man, ok := manifests[slug]
		if !ok {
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
		for _, cap := range man.Provides {
			claimedProvides[cap] = slug
		}
	}
	m.registerCoreReaderListeners()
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
	manifests := map[string]*Manifest{}
	for _, man := range m.Discover() {
		manifests[man.Slug] = man
	}
	target, ok := manifests[slug]
	if !ok {
		return fmt.Errorf("plugin %q not found", slug)
	}

	enabled := m.EnabledSlugs()
	if slices.Contains(enabled, slug) {
		return nil
	}

	// Check `provides` collisions against currently enabled plugins
	for _, activeSlug := range enabled {
		if activeMan, exists := manifests[activeSlug]; exists {
			for _, cap := range target.Provides {
				if slices.Contains(activeMan.Provides, cap) {
					return fmt.Errorf("%w: %q is already provided by %q", ErrProvidesConflict, cap, activeSlug)
				}
			}
		}
	}

	enabled = append(enabled, slug)
	if err := m.saveEnabledSlugs(enabled); err != nil {
		return err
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
	enabled := m.EnabledSlugs()
	next := make([]string, 0, len(enabled))
	for _, s := range enabled {
		if s != slug {
			next = append(next, s)
		}
	}
	if err := m.saveEnabledSlugs(next); err != nil {
		return err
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

// InstallZip validates and extracts a plugin ZIP archive into PluginsDir with Zip-Slip protection.
func (m *Manager) InstallZip(r io.ReaderAt, size int64) (*Manifest, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}

	// Find plugin.json (either at zip root or inside a single top-level directory)
	var manifestFile *zip.File
	var stripPrefix string
	for _, f := range zr.File {
		clean := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if clean == "plugin.json" {
			manifestFile = f
			stripPrefix = ""
			break
		}
		if strings.Count(clean, "/") == 1 && strings.HasSuffix(clean, "/plugin.json") {
			manifestFile = f
			stripPrefix = strings.Split(clean, "/")[0] + "/"
			break
		}
	}
	if manifestFile == nil {
		return nil, fmt.Errorf("plugin.json not found in zip archive")
	}

	rc, err := manifestFile.Open()
	if err != nil {
		return nil, err
	}
	rawMan, err := io.ReadAll(io.LimitReader(rc, 256<<10))
	_ = rc.Close()
	if err != nil {
		return nil, err
	}

	var man Manifest
	if err := json.Unmarshal(rawMan, &man); err != nil {
		return nil, fmt.Errorf("invalid plugin.json: %w", err)
	}
	if !validSlugRe.MatchString(man.Slug) {
		return nil, fmt.Errorf("invalid plugin slug %q", man.Slug)
	}

	targetDir := filepath.Join(m.Config.PluginsDir, man.Slug)
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absTarget, 0o755); err != nil {
		return nil, err
	}

	var totalWritten int64
	const maxExtractBytes = 32 << 20
	for _, f := range zr.File {
		name := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if stripPrefix != "" {
			if !strings.HasPrefix(name, stripPrefix) {
				continue
			}
			name = strings.TrimPrefix(name, stripPrefix)
		}
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		if strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
			return nil, fmt.Errorf("unsafe path in zip: %q", f.Name)
		}
		dest := filepath.Join(absTarget, filepath.FromSlash(name))
		absDest, err := filepath.Abs(dest)
		if err != nil || !strings.HasPrefix(absDest, absTarget+string(filepath.Separator)) {
			return nil, fmt.Errorf("zip-slip blocked: %q", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(absDest), 0o755); err != nil {
			return nil, err
		}
		in, err := f.Open()
		if err != nil {
			return nil, err
		}
		out, err := os.OpenFile(absDest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = in.Close()
			return nil, err
		}
		n, copyErr := io.Copy(out, io.LimitReader(in, maxExtractBytes-totalWritten+1))
		_ = in.Close()
		_ = out.Close()
		if copyErr != nil {
			return nil, copyErr
		}
		totalWritten += n
		if totalWritten > maxExtractBytes {
			return nil, fmt.Errorf("zip archive exceeds maximum extracted size")
		}
	}

	return LoadManifest(absTarget)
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
