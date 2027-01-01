package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/s3client"
)

type mediaStorageView struct {
	Enabled      bool
	Driver       string // "local" or "s3"
	Endpoint     string
	Region       string
	Bucket       string
	Prefix       string
	AccessKey    string
	PublicURL    string
	PathStyle    bool
	HasSecretKey bool
	Configured   bool
}

type envMediaStorageView struct {
	Mode         string
	Driver       string
	Bucket       string
	Prefix       string
	S3Auth       string
	S3Endpoint   string
	MediaBaseURL string
}

func (h *Handler) usesObjectMedia() bool {
	return h != nil && h.Config != nil && h.Config.UsesObjectMedia()
}

func (h *Handler) registerSettingsMediaRoutes(
	mux *http.ServeMux,
	requirePerm func(perm string, fn http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/settings/media", requirePerm("settings:manage", h.handleSettingsMediaGet))
	mux.Handle("POST /admin/settings/media/storage", requirePerm("settings:manage", h.handleSettingsMediaStoragePost))
	mux.Handle("POST /admin/settings/media/storage/test", requirePerm("settings:manage", h.handleSettingsMediaStorageTest))
	mux.Handle("POST /admin/settings/media/optimizer", requirePerm("settings:manage", h.handleSettingsMediaOptimizerPost))
	mux.Handle("POST /admin/settings/media/optimizer/optimize-all", requirePerm("settings:manage", h.handleSettingsMediaOptimizeAll))
}

func sanitizeEndpointForDisplay(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	return u.String()
}

func (h *Handler) buildEnvMediaStorageView() envMediaStorageView {
	view := envMediaStorageView{
		Mode: h.runtimeModeName(),
	}
	if h.Config == nil {
		return view
	}
	scheme, bucket, prefix, err := core.ParseMediaURI(h.Config.MediaURI)
	if err == nil {
		view.Bucket = bucket
		view.Prefix = prefix
		if scheme == "gs" {
			view.Driver = "gcs"
		} else {
			view.Driver = "s3"
		}
	}
	if h.Media != nil && h.Media.KeyedStorage() != nil {
		view.Driver = h.Media.KeyedStorage().DriverName()
	}
	authMode := strings.ToLower(strings.TrimSpace(h.Config.S3Auth))
	if authMode == "" {
		if view.Driver == "gcs" {
			authMode = s3client.AuthGCPMetadata
		} else {
			authMode = s3client.AuthSigV4
		}
	}
	view.S3Auth = authMode
	view.S3Endpoint = sanitizeEndpointForDisplay(h.Config.S3Endpoint)
	view.MediaBaseURL = strings.TrimSpace(h.Config.MediaBaseURL)
	return view
}

func (h *Handler) handleSettingsMediaGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")

	envManaged := h.usesObjectMedia()
	data := map[string]any{
		"runtime_mode":          h.runtimeModeName(),
		"env_managed_storage":   envManaged,
		"allows_batch_optimize": !envManaged,
		"optimizer":             native.LoadImageOptimizerSettings(h.Site),
	}
	if envManaged {
		data["env_storage"] = h.buildEnvMediaStorageView()
	} else {
		cfg := native.LoadCloudStorageConfig(h.Site)
		enabled := native.IsCloudStorageEnabled(h.Site)
		driver := "local"
		if enabled {
			driver = "s3"
		}
		data["storage"] = mediaStorageView{
			Enabled:      enabled,
			Driver:       driver,
			Endpoint:     cfg.Endpoint,
			Region:       cfg.Region,
			Bucket:       cfg.Bucket,
			Prefix:       cfg.Prefix,
			AccessKey:    cfg.AccessKey,
			PublicURL:    cfg.PublicURL,
			PathStyle:    cfg.PathStyle,
			HasSecretKey: strings.TrimSpace(cfg.SecretKey) != "",
			Configured:   enabled && cfg.IsConfigured(),
		}
	}
	h.render(w, r, "settings_media.html", "settings-media", data)
}

func (h *Handler) handleSettingsMediaStoragePost(w http.ResponseWriter, r *http.Request) {
	if h.usesObjectMedia() {
		http.Error(w, fmt.Sprintf("Object storage settings are managed via environment variables in %s mode.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	if h.Site == nil {
		http.NotFound(w, r)
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/media")
	if err := r.ParseForm(); err != nil {
		setFlash(w, r, "error", "Invalid form data.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	driver := strings.ToLower(strings.TrimSpace(r.FormValue("storage_driver")))
	enabledVal := "0"
	if driver == "s3" || (driver == "" && r.FormValue("enabled") == "1") {
		enabledVal = "1"
	}
	if err := h.Site.Set("plugin.cloud-storage.enabled", enabledVal, "plugin:cloud-storage"); err != nil {
		setFlash(w, r, "error", "Failed to save storage driver setting: "+core.PublicError(h.Config, "database error", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	// Preserve existing S3 credentials when switching to local storage without submitting S3 fields.
	hasS3Fields := enabledVal == "1" ||
		r.PostForm.Has("endpoint") ||
		r.PostForm.Has("bucket") ||
		r.PostForm.Has("access_key") ||
		r.PostForm.Has("secret_key")
	if hasS3Fields {
		ps := "0"
		if r.FormValue("path_style") == "1" {
			ps = "1"
		}
		items := []struct {
			k, v string
		}{
			{"plugin.cloud-storage.endpoint", strings.TrimSpace(r.FormValue("endpoint"))},
			{"plugin.cloud-storage.region", strings.TrimSpace(r.FormValue("region"))},
			{"plugin.cloud-storage.bucket", strings.TrimSpace(r.FormValue("bucket"))},
			{"plugin.cloud-storage.prefix", s3client.NormalizePrefix(r.FormValue("prefix"))},
			{"plugin.cloud-storage.access_key", strings.TrimSpace(r.FormValue("access_key"))},
			{"plugin.cloud-storage.public_url", strings.TrimSpace(r.FormValue("public_url"))},
			{"plugin.cloud-storage.path_style", ps},
		}
		for _, it := range items {
			if err := h.Site.Set(it.k, it.v, "plugin:cloud-storage"); err != nil {
				setFlash(w, r, "error", "Failed to save storage configuration: "+core.PublicError(h.Config, "database error", err))
				http.Redirect(w, r, redirectTo, http.StatusFound)
				return
			}
		}
		if sec := strings.TrimSpace(r.FormValue("secret_key")); sec != "" {
			if err := h.Site.Set("plugin.cloud-storage.secret_key", sec, "plugin:cloud-storage"); err != nil {
				setFlash(w, r, "error", "Failed to save secret key: "+core.PublicError(h.Config, "database error", err))
				http.Redirect(w, r, redirectTo, http.StatusFound)
				return
			}
		}
	}
	setFlash(w, r, "success", "Media storage settings saved.")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsMediaStorageTest(w http.ResponseWriter, r *http.Request) {
	redirectTo := core.URL(r.Context(), "/admin/settings/media")

	if h.usesObjectMedia() {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		var err error
		if h.Media != nil && h.Media.KeyedStorage() != nil {
			err = h.Media.KeyedStorage().TestConnection(ctx)
		} else {
			client, _, buildErr := s3client.NewFromCoreConfig(h.Config)
			if buildErr != nil {
				err = buildErr
			} else {
				if h.StorageHTTPClient != nil {
					client.HTTPClient = h.StorageHTTPClient
				}
				err = client.TestConnectionContext(ctx)
			}
		}
		if err != nil {
			setFlash(w, r, "error", "Object storage connection test failed: "+core.PublicError(h.Config, "check object storage configuration and credentials", err))
		} else {
			setFlash(w, r, "success", "Object storage connection succeeded.")
		}
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	cfg := native.LoadCloudStorageConfig(h.Site)
	if !cfg.IsConfigured() {
		setFlash(w, r, "error", "Please configure endpoint, bucket, access key, and secret key before testing.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if h.StorageHTTPClient == nil {
		if _, err := core.ValidateExternalURL(cfg.Endpoint); err != nil {
			setFlash(w, r, "error", "Invalid endpoint: "+err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}
	client := native.NewS3Client(cfg)
	if h.StorageHTTPClient != nil {
		client.HTTPClient = h.StorageHTTPClient
	}
	if err := client.TestConnection(); err != nil {
		setFlash(w, r, "error", "Bucket connection failed: "+err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	setFlash(w, r, "success", "Bucket connection succeeded.")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsMediaOptimizerPost(w http.ResponseWriter, r *http.Request) {
	if h.Site == nil {
		http.NotFound(w, r)
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/media#image-optimizer")

	enabledVal := "0"
	if r.FormValue("enabled") == "1" {
		enabledVal = "1"
	}
	convertWebPVal := "0"
	if r.FormValue("convert_webp") == "1" {
		convertWebPVal = "1"
	}
	genThumbsVal := "0"
	if r.FormValue("generate_thumbnails") == "1" {
		genThumbsVal = "1"
	}
	boolFields := []struct {
		key string
		val string
	}{
		{"plugin.image-optimizer.enabled", enabledVal},
		{"plugin.image-optimizer.convert_webp", convertWebPVal},
		{"plugin.image-optimizer.generate_thumbnails", genThumbsVal},
	}
	for _, bf := range boolFields {
		if err := h.Site.Set(bf.key, bf.val, "plugin:image-optimizer"); err != nil {
			setFlash(w, r, "error", "Failed to save image optimizer settings: "+core.PublicError(h.Config, "database error", err))
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}

	intFields := []struct {
		formKey string
		optKey  string
		minVal  int
		maxVal  int
		errMsg  string
		saveErr string
	}{
		{"max_width", "plugin.image-optimizer.max_width", 200, 8000, "Max width must be between 200 and 8000 pixels.", "Failed to save max width"},
		{"jpeg_quality", "plugin.image-optimizer.jpeg_quality", 30, 100, "JPEG quality must be between 30 and 100.", "Failed to save JPEG quality"},
	}
	for _, f := range intFields {
		raw := strings.TrimSpace(r.FormValue(f.formKey))
		if raw == "" {
			continue
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v < f.minVal || v > f.maxVal {
			setFlash(w, r, "error", f.errMsg)
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		if err := h.Site.Set(f.optKey, v, "plugin:image-optimizer"); err != nil {
			setFlash(w, r, "error", f.saveErr+": "+core.PublicError(h.Config, "database error", err))
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}

	setFlash(w, r, "success", "Image optimizer settings saved.")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsMediaOptimizeAll(w http.ResponseWriter, r *http.Request) {
	if h.usesObjectMedia() {
		http.Error(w, fmt.Sprintf("Batch local image optimization is unavailable in %s mode; automatic optimization runs on new uploads only.", h.runtimeModeName()), http.StatusForbidden)
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/media#image-optimizer")
	stats, err := native.OptimizeAllLocalMedia(h.DB, h.Config, h.Site)
	if err != nil {
		setFlash(w, r, "error", core.PublicError(h.Config, "Batch optimization failed", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	msg := fmt.Sprintf("Optimized %d/%d images (saved %.1f KB).", stats.Optimized, stats.Scanned, float64(stats.BytesSaved)/1024.0)
	if stats.VariantsGenerated > 0 {
		msg = fmt.Sprintf("Optimized %d/%d images and generated %d thumbnails (saved %.1f KB).", stats.Optimized, stats.Scanned, stats.VariantsGenerated, float64(stats.BytesSaved)/1024.0)
	}
	setFlash(w, r, "success", msg)
	http.Redirect(w, r, redirectTo, http.StatusFound)
}
