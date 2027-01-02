package admin

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/registry"
)

func legacyNativePluginRedirect(slug string) (string, bool) {
	switch strings.TrimSpace(slug) {
	case "cloud-storage":
		return "/admin/settings/media", true
	case "image-optimizer":
		return "/admin/settings/media#image-optimizer", true
	case "import-wordpress":
		return "/admin/settings/data#import", true
	case "backup":
		return "/admin/settings/data#backup", true
	default:
		return "", false
	}
}

func (h *Handler) registerPluginRoutes(
	mux *http.ServeMux,
	requirePerm func(perm string, fn http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/plugins", requirePerm("modules:manage", h.handlePluginsIndex))
	mux.Handle("POST /admin/plugins/upload", requirePerm("modules:manage", h.handlePluginUpload))
	mux.Handle("POST /admin/plugins/registry/install", requirePerm("modules:manage", h.handlePluginRegistryInstall))
	mux.Handle("POST /admin/plugins/registry/update", requirePerm("modules:manage", h.handlePluginRegistryUpdate))
	mux.Handle("POST /admin/plugins/{slug}/rollback", requirePerm("modules:manage", h.handlePluginRollback))
	mux.Handle("POST /admin/plugins/{slug}/restore-bundled", requirePerm("modules:manage", h.handlePluginRestoreBundled))
	mux.Handle("POST /admin/plugins/{slug}/enable", requirePerm("modules:manage", h.handlePluginEnable))
	mux.Handle("POST /admin/plugins/{slug}/disable", requirePerm("modules:manage", h.handlePluginDisable))
	mux.Handle("GET /admin/plugins/{slug}", requirePerm("modules:manage", h.handlePluginShell))
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		mux.Handle(method+" /admin/plugins/{slug}/_frame", requirePerm("modules:manage", h.handlePluginFrame))
		mux.Handle(method+" /admin/plugins/{slug}/_frame/{sub...}", requirePerm("modules:manage", h.handlePluginFrame))
	}
}

type officialPluginRow struct {
	Slug                      string
	Name                      string
	Summary                   string
	Description               string
	Author                    string
	Tags                      []string
	LatestVersion             string
	LatestSHA256              string
	LatestDisclosuresHash     string
	MinTypeDockVersion        string
	TestedUpTo                string
	ExternalRequests          []string
	PersonalData              string
	RequiredServices          []string
	InstalledExternalRequests []string
	InstalledPersonalData     string
	InstalledRequiredServices []string
	Installed                 bool
	InstalledVersion          string
	InstalledEnabled          bool
	InstalledOrigin           string
	InstalledModified         bool
	AdminEntry                string
	State                     string // available, just_installed, bundled_disabled, installed_enabled, installed_disabled, update_available, unmanaged_conflict, incompatible
	UnavailableReason         string
	DisclosureChanged         bool
	InstalledRevoked          bool
	RevokedReason             string
	RevokedAction             string
	UpdateNeedsDisable        bool
}

func (h *Handler) registryClient() (*registry.Client, error) {
	if h == nil {
		return nil, errors.New("admin handler is not initialized")
	}
	registryInitMu.Lock()
	defer registryInitMu.Unlock()
	if h.Registry != nil {
		return h.Registry, nil
	}
	c, err := registry.NewClientFromConfig(h.Config, h.Site)
	if err != nil {
		return nil, err
	}
	h.Registry = c
	return c, nil
}

type pluginFeatureBadge struct {
	Label string
	Class string
	Title string
}

type installedPluginRow struct {
	plugin.PluginInfo
	FeatureBadges []pluginFeatureBadge
}

func buildInstalledPluginRow(tr i18n.Translator, info plugin.PluginInfo) installedPluginRow {
	var badges []pluginFeatureBadge

	if info.Manifest != nil {
		for _, capName := range info.Manifest.Provides {
			c := strings.TrimSpace(capName)
			if c != "" {
				badges = append(badges, pluginFeatureBadge{
					Label: c,
					Class: "badge-muted",
				})
			}
		}
		for _, sc := range info.Manifest.ReaderScopes {
			s := strings.TrimSpace(sc)
			if s != "" {
				badges = append(badges, pluginFeatureBadge{
					Label: "scope: " + s,
					Class: "badge-muted",
					Title: "Allowed reader_scopes",
				})
			}
		}
	}

	caps := info.Capabilities
	if len(caps.SourceProviders) > 0 {
		for _, key := range caps.SourceProviders {
			badges = append(badges, pluginFeatureBadge{
				Label: "source: " + key,
				Class: "badge-muted",
				Title: tr.Text("plugins.cap.external_source", nil),
			})
		}
	} else if caps.HasSource {
		badges = append(badges, pluginFeatureBadge{
			Label: tr.Text("plugins.cap.external_source", nil),
			Class: "badge-muted",
		})
	}

	if caps.HasReaderAuth && (info.Manifest == nil || len(info.Manifest.ReaderScopes) == 0) {
		badges = append(badges, pluginFeatureBadge{
			Label: tr.Text("plugins.cap.reader_auth", nil),
			Class: "badge-muted",
		})
	}

	if caps.HasBlocks {
		label := tr.Text("plugins.cap.blocks", nil)
		title := ""
		if len(caps.Components) > 1 {
			label = fmt.Sprintf("%s ×%d", label, len(caps.Components))
			title = strings.Join(caps.Components, ", ")
		} else if len(caps.Components) == 1 {
			title = caps.Components[0]
		}
		badges = append(badges, pluginFeatureBadge{
			Label: label,
			Class: "badge-muted",
			Title: title,
		})
	}

	if caps.HasRedirect {
		badges = append(badges, pluginFeatureBadge{
			Label: tr.Text("plugins.cap.redirect", nil),
			Class: "badge-muted",
		})
	}

	if caps.HasPublicRoute {
		badges = append(badges, pluginFeatureBadge{
			Label: tr.Text("plugins.cap.routes", nil),
			Class: "badge-muted",
		})
	}

	if caps.HasEventHooks {
		badges = append(badges, pluginFeatureBadge{
			Label: tr.Text("plugins.cap.hooks", nil),
			Class: "badge-muted",
		})
	}

	if caps.HasAdminUI {
		badges = append(badges, pluginFeatureBadge{
			Label: tr.Text("plugins.cap.admin_ui", nil),
			Class: "badge-muted",
		})
	}

	return installedPluginRow{
		PluginInfo:    info,
		FeatureBadges: badges,
	}
}

func (h *Handler) handlePluginsIndex(w http.ResponseWriter, r *http.Request) {
	view := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("view")))
	if view != "official" {
		view = "installed"
	}

	locale := h.adminLanguage(r)
	pkgManaged := h.usesPackageStore()

	data := map[string]any{
		"view":                    view,
		"stateless":               pkgManaged,
		"official_query":          strings.TrimSpace(r.URL.Query().Get("q")),
		"official_just_installed": strings.TrimSpace(r.URL.Query().Get("installed")),
	}

	if view == "official" {
		// Only contact the verified registry when the admin explicitly opens the Official Plugins tab,
		// and skip installed-plugin filesystem inspection since this tab does not render dropin_plugins.
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		justInstalled := strings.TrimSpace(r.URL.Query().Get("installed"))
		rows, catalogErr, catalogGen := h.buildOfficialPluginRows(r, locale, q, justInstalled)
		data["official_plugins"] = rows
		data["official_error"] = catalogErr
		data["official_catalog_gen"] = catalogGen
	} else {
		tr := h.locales.translator(locale)
		var dropins []installedPluginRow
		if h.Plugins != nil {
			for _, item := range h.Plugins.List() {
				if !item.Manifest.Native {
					dropins = append(dropins, buildInstalledPluginRow(tr, item))
				}
			}
		}
		data["plugins"] = dropins
		data["dropin_plugins"] = dropins
	}

	h.render(w, r, "plugins_index.html", "plugins", data)
}

func (h *Handler) buildOfficialPluginRows(r *http.Request, locale, query, justInstalled string) ([]officialPluginRow, string, uint64) {
	client, err := h.registryClient()
	if err != nil {
		return nil, formatRegistryUIError(err), 0
	}
	vc, err := client.BrowseCatalog(r.Context())
	if err != nil {
		return nil, formatRegistryUIError(err), 0
	}

	managedMap := map[string]plugin.ManagedPluginInfo{}
	if h.Plugins != nil {
		managed, listErr := h.Plugins.ListManaged()
		if listErr != nil {
			return nil, "Failed to inspect installed plugins: " + listErr.Error(), vc.Catalog.Generation
		}
		for _, m := range managed {
			managedMap[m.Slug] = m
		}
	}

	matched := vc.Catalog.Search(query, locale)
	rows := make([]officialPluginRow, 0, len(matched))
	for i := range matched {
		entry := &matched[i]
		loc := entry.Localized(locale)
		rel, hasCompat := entry.LatestCompatibleRelease(core.Version)
		disc := entry.EffectiveDisclosures(rel)

		row := officialPluginRow{
			Slug:                  entry.Slug,
			Name:                  loc.Name,
			Summary:               loc.Summary,
			Description:           loc.Description,
			Author:                entry.Author,
			Tags:                  entry.Tags,
			LatestDisclosuresHash: disc.Digest(),
			ExternalRequests:      disc.ExternalRequests,
			PersonalData:          disc.PersonalData,
			RequiredServices:      disc.RequiredServices,
		}
		if hasCompat && rel != nil {
			row.LatestVersion = rel.Version
			row.LatestSHA256 = rel.SHA256
			row.MinTypeDockVersion = rel.MinTypeDockVersion
			row.TestedUpTo = rel.TestedUpTo
		}

		installed, isInstalled := managedMap[entry.Slug]
		if isInstalled {
			row.Installed = true
			row.InstalledVersion = installed.Version
			row.InstalledEnabled = installed.Enabled
			row.InstalledOrigin = installed.Origin
			row.InstalledModified = installed.Modified
			row.AdminEntry = installed.AdminEntry
			if installed.Record != nil && installed.Record.Disclosures != nil {
				row.InstalledExternalRequests = installed.Record.Disclosures.ExternalRequests
				row.InstalledPersonalData = installed.Record.Disclosures.PersonalData
				row.InstalledRequiredServices = installed.Record.Disclosures.RequiredServices
			}
			if rev, isRevoked := entry.RevocationFor(installed.Version); isRevoked {
				row.InstalledRevoked = true
				row.RevokedReason = rev.Reason
				row.RevokedAction = rev.RecommendedAction
			}
		}

		row.State, row.UnavailableReason, row.DisclosureChanged, row.UpdateNeedsDisable = classifyOfficialRowState(
			vc.Catalog.RegistryID, entry, rel, hasCompat, installed, isInstalled, justInstalled == entry.Slug, disc,
		)
		rows = append(rows, row)
	}
	return rows, "", vc.Catalog.Generation
}

func classifyOfficialRowState(
	registryID string,
	entry *registry.CatalogPlugin,
	rel *registry.CatalogRelease,
	hasCompat bool,
	installed plugin.ManagedPluginInfo,
	isInstalled bool,
	isJustInstalled bool,
	latestDisc plugin.Disclosures,
) (state string, reason string, disclosureChanged bool, updateNeedsDisable bool) {
	if isInstalled {
		sameRegistry := installed.Record != nil &&
			strings.TrimSpace(installed.Record.RegistryID) != "" &&
			strings.TrimSpace(installed.Record.RegistryID) == strings.TrimSpace(registryID)
		if isJustInstalled && !installed.Enabled && installed.Origin == plugin.OriginRegistry && !installed.Modified && sameRegistry {
			return "just_installed", "", false, false
		}
		if installed.Origin == plugin.OriginBundled {
			if installed.Enabled {
				return "installed_enabled", "", false, false
			}
			return "bundled_disabled", "", false, false
		}
		if installed.Origin == plugin.OriginRegistry && !installed.Modified && sameRegistry {
			if hasCompat && rel != nil {
				if cmp, ok := core.CompareSemver(rel.Version, installed.Version); ok && cmp > 0 {
					if installed.Record.Disclosures != nil {
						disclosureChanged = !installed.Record.Disclosures.Equal(latestDisc)
					} else {
						disclosureChanged = len(latestDisc.ExternalRequests) > 0 || strings.TrimSpace(latestDisc.PersonalData) != "" || len(latestDisc.RequiredServices) > 0
					}
					return "update_available", "", disclosureChanged, installed.Enabled
				}
			}
			if installed.Enabled {
				return "installed_enabled", "", false, false
			}
			return "installed_disabled", "", false, false
		}
		// Manual, local CLI, native, different registry, modified, or unknown: preserve existing version.
		return "unmanaged_conflict", "", false, false
	}

	if !hasCompat || rel == nil {
		if len(entry.Releases) > 0 && len(entry.Revoked) >= len(entry.Releases) {
			return "incompatible", "All published releases for this plugin are currently revoked.", false, false
		}
		return "incompatible", fmt.Sprintf("No compatible release is available for TypeDock %s.", core.Version), false, false
	}
	return "available", "", false, false
}

func formatRegistryUIError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, registry.ErrNoTrustedRegistryKeys):
		return "Official plugin catalog is unavailable because no trusted registry signing keys are configured. Local ZIP installation and existing plugins remain available."
	case errors.Is(err, registry.ErrCatalogExpired):
		return "Official plugin catalog signature has expired. Retry later or install a plugin from a local ZIP."
	case errors.Is(err, registry.ErrInvalidSignature):
		return "Official plugin catalog failed signature verification and was rejected."
	case errors.Is(err, registry.ErrCatalogRollback):
		return "Official plugin catalog failed freshness/generation verification and was rejected."
	default:
		return "Official plugin catalog could not be loaded: " + err.Error()
	}
}

func officialRedirectURL(r *http.Request, q, installedSlug string) string {
	vals := url.Values{}
	vals.Set("view", "official")
	if strings.TrimSpace(q) != "" {
		vals.Set("q", strings.TrimSpace(q))
	}
	if strings.TrimSpace(installedSlug) != "" {
		vals.Set("installed", strings.TrimSpace(installedSlug))
	}
	return core.URL(r.Context(), "/admin/plugins?"+vals.Encode())
}

func (h *Handler) handlePluginRegistryInstall(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := strings.TrimSpace(r.FormValue("slug"))
	version := strings.TrimSpace(r.FormValue("version"))
	sha256Hex := strings.TrimSpace(r.FormValue("sha256"))
	disclosuresHash := strings.TrimSpace(r.FormValue("disclosures_hash"))
	q := strings.TrimSpace(r.FormValue("q"))

	if slug == "" || version == "" || sha256Hex == "" || disclosuresHash == "" {
		setFlash(w, r, "error", "Plugin installation request is missing slug, version, hash, or disclosure digest. Refresh the list and try again.")
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}
	client, err := h.registryClient()
	if err != nil {
		setFlash(w, r, "error", formatRegistryUIError(err))
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}

	res, _, _, err := registry.InstallPlugin(r.Context(), client, h.Plugins, registry.InstallOptions{
		Slug:                    slug,
		Version:                 version,
		ExpectedSHA256:          sha256Hex,
		ExpectedDisclosuresHash: disclosuresHash,
		CreatedBy:               currentUserID(r),
		Mode:                    plugin.InstallModeNew,
	})
	if err != nil {
		setFlash(w, r, "error", "Official plugin install failed: "+err.Error())
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}
	setFlash(w, r, "success", fmt.Sprintf("Installed plugin %q (%s v%s) in disabled state. Click Enable below to activate it.", res.Manifest.Name, res.Manifest.Slug, res.Manifest.Version))
	http.Redirect(w, r, officialRedirectURL(r, q, res.Manifest.Slug), http.StatusFound)
}

func (h *Handler) handlePluginRegistryUpdate(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := strings.TrimSpace(r.FormValue("slug"))
	version := strings.TrimSpace(r.FormValue("version"))
	sha256Hex := strings.TrimSpace(r.FormValue("sha256"))
	disclosuresHash := strings.TrimSpace(r.FormValue("disclosures_hash"))
	confirm := strings.TrimSpace(r.FormValue("confirm_update"))
	q := strings.TrimSpace(r.FormValue("q"))

	if slug == "" || version == "" || sha256Hex == "" || disclosuresHash == "" {
		setFlash(w, r, "error", "Plugin update request is missing slug, version, hash, or disclosure digest. Refresh the list and try again.")
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}
	if confirm != "1" {
		setFlash(w, r, "error", "Please confirm the version and disclosure changes before updating.")
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}
	client, err := h.registryClient()
	if err != nil {
		setFlash(w, r, "error", formatRegistryUIError(err))
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}

	res, _, _, err := registry.InstallPlugin(r.Context(), client, h.Plugins, registry.InstallOptions{
		Slug:                    slug,
		Version:                 version,
		ExpectedSHA256:          sha256Hex,
		ExpectedDisclosuresHash: disclosuresHash,
		CreatedBy:               currentUserID(r),
		Mode:                    plugin.InstallModeUpdate,
	})
	if err != nil {
		setFlash(w, r, "error", "Official plugin update failed: "+err.Error())
		http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
		return
	}
	setFlash(w, r, "success", fmt.Sprintf("Updated plugin %q (%s) to v%s (disabled).", res.Manifest.Name, res.Manifest.Slug, res.Manifest.Version))
	http.Redirect(w, r, officialRedirectURL(r, q, ""), http.StatusFound)
}

func (h *Handler) handlePluginEnable(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	kind := "Plugin"
	if man := h.Plugins.ManifestBySlug(slug); man != nil && man.Native {
		kind = "Module"
	}
	if err := h.Plugins.Enable(slug); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", kind+" \""+slug+"\" enabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
}

func (h *Handler) handlePluginDisable(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	slug := r.PathValue("slug")
	kind := "Plugin"
	if man := h.Plugins.ManifestBySlug(slug); man != nil && man.Native {
		kind = "Module"
	}
	if err := h.Plugins.Disable(slug); err != nil {
		setFlash(w, r, "error", err.Error())
	} else {
		setFlash(w, r, "success", kind+" \""+slug+"\" disabled.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
}

func (h *Handler) handlePluginUpload(w http.ResponseWriter, r *http.Request) {
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	raw, err := h.readUploadedZip(w, r, "plugin_zip")
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}

	man, err := h.Plugins.InstallZipBytes(raw, currentUserID(r))
	if err != nil {
		setFlash(w, r, "error", "Plugin install failed: "+err.Error())
	} else {
		setFlash(w, r, "success", "Plugin \""+man.Name+"\" ("+man.Slug+") installed. Enable it below to activate.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
}

func (h *Handler) handlePluginShell(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if target, ok := legacyNativePluginRedirect(slug); ok {
		http.Redirect(w, r, core.URL(r.Context(), target), http.StatusFound)
		return
	}
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	man := h.Plugins.ManifestBySlug(slug)
	if man == nil || !h.Plugins.IsEnabled(slug) {
		setFlash(w, r, "error", "Plugin \""+slug+"\" is not enabled.")
		http.Redirect(w, r, core.URL(r.Context(), "/admin/plugins"), http.StatusFound)
		return
	}
	frameURL := core.URL(r.Context(), "/admin/plugins/"+slug+"/_frame/")
	h.render(w, r, "plugin_shell.html", "plugin:"+slug, map[string]any{
		"plugin":    man,
		"frame_url": frameURL,
	})
}

func (h *Handler) handlePluginFrame(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if r.Method == http.MethodGet {
		if target, ok := legacyNativePluginRedirect(slug); ok {
			http.Redirect(w, r, core.URL(r.Context(), target), http.StatusFound)
			return
		}
	}
	if h.Plugins == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")
	w.Header().Add("Vary", "Accept-Language")
	locale := h.adminLanguage(r)
	ctx := i18n.WithLocale(r.Context(), locale)
	ctx = i18n.WithTranslator(ctx, h.locales.translator(locale))
	h.Plugins.HandleAdminFrame(w, r.WithContext(ctx))
}
