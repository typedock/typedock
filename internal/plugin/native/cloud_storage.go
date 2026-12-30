package native

import (
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/s3client"
)

// S3Config aliases the shared S3/R2/MinIO configuration struct.
type S3Config = s3client.Config

// S3Client aliases the shared pure-Go AWS SigV4 client.
type S3Client = s3client.Client

// NewS3Client creates a new SigV4 S3 client.
func NewS3Client(cfg S3Config) *S3Client {
	return s3client.New(cfg)
}

// IsCloudStorageEnabled resolves whether standard-mode S3/R2 media offloading is enabled.
// Precedence:
//  1. Explicit site option "plugin.cloud-storage.enabled" ("1"/"0", bool, or int).
//  2. Legacy fallback: true if "cloud-storage" is present in "plugins.enabled", false otherwise.
func IsCloudStorageEnabled(site *content.SiteService) bool {
	return isCoreModuleEnabled(site, "cloud-storage")
}

// LoadCloudStorageConfig reads S3/R2 configuration from the legacy-compatible plugin.cloud-storage.* site_options keys.
func LoadCloudStorageConfig(site *content.SiteService) S3Config {
	if site == nil {
		return S3Config{Region: "auto", PathStyle: true}
	}
	return S3Config{
		Endpoint:  site.GetString("plugin.cloud-storage.endpoint", ""),
		Region:    site.GetString("plugin.cloud-storage.region", "auto"),
		Bucket:    site.GetString("plugin.cloud-storage.bucket", ""),
		AccessKey: site.GetString("plugin.cloud-storage.access_key", ""),
		SecretKey: site.GetString("plugin.cloud-storage.secret_key", ""),
		PublicURL: site.GetString("plugin.cloud-storage.public_url", ""),
		Prefix:    s3client.NormalizePrefix(site.GetString("plugin.cloud-storage.prefix", "")),
		PathStyle: site.GetString("plugin.cloud-storage.path_style", "1") == "1",
	}
}

// CloudStorageDriver implements media.RemoteStorageDriver backed by site_options (standard mode).
// When S3/R2 credentials are not configured, Put returns ("", nil) so media.Service falls back to local disk.
type CloudStorageDriver struct {
	Site           *content.SiteService
	TestHTTPClient *http.Client
}

// NewCloudStorageDriver creates a standard-mode S3/R2 remote storage driver bound to site.
func NewCloudStorageDriver(site *content.SiteService) *CloudStorageDriver {
	return &CloudStorageDriver{Site: site}
}

func (d *CloudStorageDriver) newClient(cfg S3Config) *S3Client {
	client := NewS3Client(cfg)
	if d != nil && d.TestHTTPClient != nil {
		client.HTTPClient = d.TestHTTPClient
	}
	return client
}

// Put implements media.RemoteStorageDriver.
// Returns ("", nil) when S3/R2 offloading is disabled or incomplete so media.Service stores locally.
func (d *CloudStorageDriver) Put(relPath, contentType string, data []byte) (string, error) {
	if d == nil || d.Site == nil {
		return "", nil
	}
	if !IsCloudStorageEnabled(d.Site) {
		return "", nil
	}
	cfg := LoadCloudStorageConfig(d.Site)
	if !cfg.IsConfigured() {
		return "", nil
	}
	cleanRel := strings.TrimLeft(relPath, "/")
	key := s3client.JoinKey(cfg.Prefix, cleanRel)
	client := d.newClient(cfg)
	if err := client.PutObject(key, contentType, data); err != nil {
		return "", err
	}
	if pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"); pub != "" {
		return pub + "/" + cleanRel, nil
	}
	return client.ObjectURL(key)
}

// Delete implements media.RemoteStorageDriver, best-effort deleting an offloaded object from S3/R2.
func (d *CloudStorageDriver) Delete(storedPath string) error {
	if d == nil || d.Site == nil {
		return nil
	}
	if !IsCloudStorageEnabled(d.Site) {
		return nil
	}
	cfg := LoadCloudStorageConfig(d.Site)
	if !cfg.IsConfigured() {
		return nil
	}
	key := extractCloudStorageKey(cfg, storedPath)
	if key == "" {
		return nil
	}
	return d.newClient(cfg).DeleteObject(key)
}

func extractCloudStorageKey(cfg S3Config, storedPath string) string {
	storedPath = strings.TrimSpace(storedPath)
	if storedPath == "" {
		return ""
	}
	prefix := s3client.NormalizePrefix(cfg.Prefix)
	if pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"); pub != "" {
		if strings.HasPrefix(storedPath, pub+"/") {
			tail := strings.TrimLeft(strings.TrimPrefix(storedPath, pub+"/"), "/")
			if prefix != "" && !strings.HasPrefix(tail, prefix+"/") {
				return prefix + "/" + tail
			}
			return tail
		}
	}
	if strings.HasPrefix(storedPath, "http://") || strings.HasPrefix(storedPath, "https://") {
		if u, err := url.Parse(storedPath); err == nil {
			path := strings.TrimLeft(u.Path, "/")
			bucketPrefix := cfg.Bucket + "/"
			if strings.HasPrefix(path, bucketPrefix) {
				return strings.TrimPrefix(path, bucketPrefix)
			}
			return path
		}
		return ""
	}
	clean := strings.TrimLeft(storedPath, "/")
	if prefix != "" && strings.HasPrefix(clean, prefix+"/") {
		return clean
	}
	if !strings.HasPrefix(clean, "uploads/") {
		clean = "uploads/" + clean
	}
	return s3client.JoinKey(prefix, clean)
}

// CloudStoragePlugin registers S3/R2 storage configuration and provides the "storage" capability.
type CloudStoragePlugin struct {
	ctx            *plugin.NativeContext
	TestHTTPClient *http.Client // optional override for unit tests
}

func NewCloudStoragePlugin() *CloudStoragePlugin { return &CloudStoragePlugin{} }

func (p *CloudStoragePlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "cloud-storage",
		Name:        "Cloud Storage (S3 / R2)",
		Version:     "1.1.0",
		Description: "Pure-Go AWS SigV4 client for S3, Cloudflare R2, and MinIO media offloading.",
		Author:      "TypeDock",
		Native:      true,
	}
}

func (p *CloudStoragePlugin) Init(ctx *plugin.NativeContext) error {
	p.ctx = ctx
	ctx.RegisterAdminMenu("Cloud Storage")
	ctx.RegisterAdminRoute("GET", "/", p.handleIndex)
	ctx.RegisterAdminRoute("POST", "/save", p.handleSave)
	ctx.RegisterAdminRoute("POST", "/test", p.handleTest)
	if ctx.Media != nil && (ctx.Config == nil || !ctx.Config.UsesObjectMedia()) {
		ctx.Media.SetStorageDriver(p)
	}
	return nil
}

func (p *CloudStoragePlugin) Shutdown() error {
	if p.ctx != nil && p.ctx.Media != nil && (p.ctx.Config == nil || !p.ctx.Config.UsesObjectMedia()) {
		p.ctx.Media.SetStorageDriver(nil)
	}
	return nil
}

func (p *CloudStoragePlugin) isConfigured(cfg S3Config) bool {
	return cfg.IsConfigured()
}

func (p *CloudStoragePlugin) newClient(cfg S3Config) *S3Client {
	client := NewS3Client(cfg)
	if p.TestHTTPClient != nil {
		client.HTTPClient = p.TestHTTPClient
	}
	return client
}

func (p *CloudStoragePlugin) driver() *CloudStorageDriver {
	if p.ctx == nil || p.ctx.Site == nil {
		return nil
	}
	return &CloudStorageDriver{
		Site:           p.ctx.Site,
		TestHTTPClient: p.TestHTTPClient,
	}
}

// Put implements media.RemoteStorageDriver. If S3 credentials are not configured yet, it returns ("", nil)
// so media.Service seamlessly falls back to local disk storage.
// When Prefix is set, objects are stored under "<prefix>/<relPath>" in S3 while PublicURL (if set)
// is joined directly with "<relPath>" so operators can use either a CDN origin path or a manual prefix in PublicURL.
func (p *CloudStoragePlugin) Put(relPath, contentType string, data []byte) (string, error) {
	return p.driver().Put(relPath, contentType, data)
}

// Delete implements media.RemoteStorageDriver, best-effort deleting an offloaded object from S3/R2.
func (p *CloudStoragePlugin) Delete(storedPath string) error {
	return p.driver().Delete(storedPath)
}

func (p *CloudStoragePlugin) loadConfig() S3Config {
	if p.ctx == nil {
		return LoadCloudStorageConfig(nil)
	}
	return LoadCloudStorageConfig(p.ctx.Site)
}

func (p *CloudStoragePlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
	if p.ctx != nil && p.ctx.Config != nil && p.ctx.Config.UsesObjectMedia() {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, wErr := fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}.box{background:#eff6ff;border:1px solid #bfdbfe;color:#1e3a8a;padding:14px 16px;border-radius:8px;max-width:560px;font-size:14px;line-height:1.6}</style></head><body><h2>Cloud Storage (Environment Managed)</h2><div class="box">In %s mode, object storage is configured exclusively via environment variables (<code>TYPEDOCK_MEDIA_URI</code>, <code>S3_AUTH</code>, and optional <code>TYPEDOCK_MEDIA_BASE_URL</code>). Changes in this UI are disabled to prevent configuration drift.</div></body></html>`, html.EscapeString(string(p.ctx.Config.EffectiveMode()))); wErr != nil {
			slog.Debug("write environment-managed cloud storage notice failed", "err", wErr)
		}
		return
	}
	tr := adminLabel(r)
	cfg := p.loadConfig()
	base := core.URL(r.Context(), "/admin/plugins/cloud-storage/_frame")
	csrf := html.EscapeString(auth.CSRFToken(r.Context()))
	msg := html.EscapeString(r.URL.Query().Get("msg"))
	errMsg := html.EscapeString(r.URL.Query().Get("err"))

	banner := ""
	if msg != "" {
		banner = `<div class="ok">` + msg + `</div>`
	} else if errMsg != "" {
		banner = `<div class="err">` + errMsg + `</div>`
	}
	checked := ""
	if cfg.PathStyle {
		checked = " checked"
	}

	secretPlaceholder := ""
	if cfg.SecretKey != "" {
		secretPlaceholder = tr("native.cloud-storage.secret_keep", "Leave blank to keep existing secret key")
	}

	statusNote := tr("native.cloud-storage.instructions", "Configure endpoint, bucket, and keys below to automatically offload new media uploads to S3/R2 (falls back to local disk when blank).")
	if p.isConfigured(cfg) {
		statusNote = tr("native.cloud-storage.active", "Active bucket:") + " " + html.EscapeString(cfg.Bucket)
		if cfg.Prefix != "" {
			statusNote += " / " + html.EscapeString(cfg.Prefix)
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, wErr := fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}
h2{margin:0 0 14px;font-size:18px}label{display:block;font-size:13px;font-weight:600;margin:10px 0 4px}
input[type=text],input[type=url],input[type=password]{width:100%%;max-width:480px;padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:14px}
button{margin-top:14px;background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer;font-size:13px}
.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.err{background:#fee2e2;color:#991b1b;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.note{font-size:12px;color:#475569;margin:0 0 14px}
.hint{font-size:12px;color:#64748b;margin:4px 0 0;max-width:480px}
</style></head><body><h2>%s</h2><p class="note">%s</p>%s
<form method="post" action="%s/save">
<input type="hidden" name="_csrf_token" value="%s">
<label>%s</label><input type="url" name="endpoint" value="%s" placeholder="https://&lt;account&gt;.r2.cloudflarestorage.com">
<label>%s</label><input type="text" name="region" value="%s" placeholder="%s">
<label>%s</label><input type="text" name="bucket" value="%s" placeholder="typedock-media">
<label>%s</label><input type="text" name="prefix" value="%s" placeholder="e.g. media (optional)">
<p class="hint">%s</p>
<label>%s</label><input type="text" name="access_key" value="%s">
<label>%s</label><input type="password" name="secret_key" value="" placeholder="%s" autocomplete="new-password">
<label>%s</label><input type="url" name="public_url" value="%s" placeholder="https://cdn.example.com">
<label style="margin-top:12px"><input type="checkbox" name="path_style" value="1"%s> %s</label>
<div><button type="submit">%s</button></div></form>
<form method="post" action="%s/test" style="margin-top:12px">
<input type="hidden" name="_csrf_token" value="%s">
<button type="submit" style="background:#334155">%s</button></form></body></html>`,
		tr("native.cloud-storage.title", "S3 / Cloudflare R2 Configuration"),
		statusNote,
		banner,
		html.EscapeString(base),
		csrf,
		tr("native.cloud-storage.endpoint", "Endpoint URL"),
		html.EscapeString(cfg.Endpoint),
		tr("native.cloud-storage.region", "Region"),
		html.EscapeString(cfg.Region),
		tr("native.cloud-storage.region_hint", "auto or us-east-1"),
		tr("native.cloud-storage.bucket", "Bucket"),
		html.EscapeString(cfg.Bucket),
		tr("native.cloud-storage.prefix", "Key Prefix (optional)"),
		html.EscapeString(cfg.Prefix),
		tr("native.cloud-storage.prefix_hint", "Prepended to S3 object keys (e.g. prefix/uploads/...). Not automatically added to Public CDN URL, so you can configure a CDN origin path or include the prefix manually in Public CDN URL."),
		tr("native.cloud-storage.access_key", "Access Key ID"),
		html.EscapeString(cfg.AccessKey),
		tr("native.cloud-storage.secret_key", "Secret Access Key"),
		html.EscapeString(secretPlaceholder),
		tr("native.cloud-storage.public_url", "Public CDN URL (optional)"),
		html.EscapeString(cfg.PublicURL),
		checked,
		tr("native.cloud-storage.path_style", "Use Path-Style URLs (recommended for R2 / MinIO)"),
		tr("native.cloud-storage.save", "Save Configuration"),
		html.EscapeString(base),
		csrf,
		tr("native.cloud-storage.test", "Test Bucket Connection")); wErr != nil {
		slog.Debug("write cloud storage index response", "err", wErr)
	}
}

func (p *CloudStoragePlugin) handleSave(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/cloud-storage/_frame/")
	if p.ctx != nil && p.ctx.Config != nil && p.ctx.Config.UsesObjectMedia() {
		redirectWithMsg(w, r, base, "err", fmt.Sprintf("Cloud storage settings are managed via environment variables in %s mode.", p.ctx.Config.EffectiveMode()))
		return
	}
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
		if err := p.ctx.Site.Set(it.k, it.v, "plugin:cloud-storage"); err != nil {
			redirectWithMsg(w, r, base, "err", "Failed to save configuration: "+err.Error())
			return
		}
	}
	if sec := strings.TrimSpace(r.FormValue("secret_key")); sec != "" {
		if err := p.ctx.Site.Set("plugin.cloud-storage.secret_key", sec, "plugin:cloud-storage"); err != nil {
			redirectWithMsg(w, r, base, "err", "Failed to save secret key: "+err.Error())
			return
		}
	}
	redirectWithMsg(w, r, base, "msg", "Configuration saved")
}

func (p *CloudStoragePlugin) handleTest(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/cloud-storage/_frame/")
	cfg := p.loadConfig()
	if _, err := core.ValidateExternalURL(cfg.Endpoint); err != nil {
		redirectWithMsg(w, r, base, "err", "Invalid endpoint: "+err.Error())
		return
	}
	client := p.newClient(cfg)
	if err := client.TestConnection(); err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, base, "msg", "Bucket connection succeeded")
}
