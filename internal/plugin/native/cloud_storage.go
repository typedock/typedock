package native

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/plugin"
)

// S3Config holds S3 / Cloudflare R2 / MinIO connection settings.
type S3Config struct {
	Endpoint  string
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	PublicURL string
	PathStyle bool
}

// S3Client is a pure-Go AWS Signature Version 4 S3-compatible object storage client.
type S3Client struct {
	Cfg        S3Config
	HTTPClient *http.Client
	Now        func() time.Time
}

func newSafeS3HTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	allowPrivate := strings.TrimSpace(os.Getenv("S3_ALLOW_PRIVATE")) == "1"
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve s3 host %q: %w", host, err)
			}
			lowerHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			allowLoopback := lowerHost == "localhost" || lowerHost == "127.0.0.1" || lowerHost == "::1"
			var safeIP net.IP
			for _, ipa := range ips {
				if allowLoopback && ipa.IP.IsLoopback() {
					safeIP = ipa.IP
					break
				}
				if !core.IsPrivateOrReservedIP(ipa.IP) {
					safeIP = ipa.IP
					break
				}
			}
			if safeIP == nil {
				return nil, fmt.Errorf("s3 endpoint %q resolves to blocked private/metadata address (set S3_ALLOW_PRIVATE=1 to allow private S3 endpoints)", host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		// Never follow redirects on SigV4-signed requests to prevent Authorization header leakage.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func NewS3Client(cfg S3Config) *S3Client {
	if cfg.Region == "" {
		cfg.Region = "auto"
	}
	return &S3Client{
		Cfg:        cfg,
		HTTPClient: newSafeS3HTTPClient(15 * time.Second),
		Now:        func() time.Time { return time.Now().UTC() },
	}
}

func validateS3BucketName(bucket string) error {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return fmt.Errorf("s3 bucket is required")
	}
	if strings.ContainsAny(bucket, "/?#@\\ \t\r\n") || strings.Contains(bucket, "..") {
		return fmt.Errorf("invalid s3 bucket name %q", bucket)
	}
	return nil
}

func (c *S3Client) objectURL(key string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(c.Cfg.Endpoint), "/")
	if base == "" {
		return "", fmt.Errorf("s3 endpoint is required")
	}
	if err := validateS3BucketName(c.Cfg.Bucket); err != nil {
		return "", err
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported s3 endpoint scheme %q", u.Scheme)
	}
	if u.Hostname() == "" || u.User != nil {
		return "", fmt.Errorf("invalid s3 endpoint URL")
	}
	cleanKey := strings.TrimLeft(key, "/")
	if c.Cfg.PathStyle || strings.Contains(u.Host, "localhost") || strings.Contains(u.Host, "127.0.0.1") || strings.Contains(u.Host, "r2.cloudflarestorage.com") {
		if cleanKey == "" {
			u.Path = "/" + c.Cfg.Bucket
		} else {
			u.Path = "/" + c.Cfg.Bucket + "/" + cleanKey
		}
	} else {
		u.Host = c.Cfg.Bucket + "." + u.Host
		u.Path = "/" + cleanKey
	}
	return u.String(), nil
}

// SignRequest applies AWS Signature Version 4 (AWS4-HMAC-SHA256) headers to req.
func (c *S3Client) SignRequest(req *http.Request, payload []byte) {
	now := c.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	payloadHash := sha256Hex(payload)
	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := canonicalizeQuery(req.URL.Query())

	signedHeaderNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		signedHeaderNames = append(signedHeaderNames, "content-type")
	}
	sort.Strings(signedHeaderNames)

	var canonicalHeaders strings.Builder
	for _, h := range signedHeaderNames {
		val := strings.TrimSpace(req.Header.Get(h))
		if h == "host" {
			val = req.URL.Host
		}
		canonicalHeaders.WriteString(h)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(val)
		canonicalHeaders.WriteByte('\n')
	}
	signedHeadersStr := strings.Join(signedHeaderNames, ";")

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeadersStr,
		payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, c.Cfg.Region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.Cfg.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.Cfg.Region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.Cfg.AccessKey, scope, signedHeadersStr, signature,
	)
	req.Header.Set("Authorization", authHeader)
}

func (c *S3Client) PutObject(key, contentType string, data []byte) error {
	target, err := c.objectURL(key)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	c.SignRequest(req, data)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("s3 PUT %s failed (%d): %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *S3Client) GetObject(key string) ([]byte, error) {
	target, err := c.objectURL(key)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	c.SignRequest(req, nil)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("s3 GET %s failed (%d)", key, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (c *S3Client) DeleteObject(key string) error {
	target, err := c.objectURL(key)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	c.SignRequest(req, nil)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 DELETE %s failed (%d)", key, resp.StatusCode)
	}
	return nil
}

func (c *S3Client) TestConnection() error {
	target, err := c.objectURL("")
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodHead, target, nil)
	if err != nil {
		return err
	}
	c.SignRequest(req, nil)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("bucket HEAD returned status %d", resp.StatusCode)
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func canonicalizeQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	return strings.Join(parts, "&")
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
		Version:     "1.0.0",
		Description: "Pure-Go AWS SigV4 client for S3, Cloudflare R2, and MinIO media offloading.",
		Author:      "TypeDock",
		Provides:    []string{"storage"},
		Native:      true,
	}
}

func (p *CloudStoragePlugin) Init(ctx *plugin.NativeContext) error {
	p.ctx = ctx
	ctx.RegisterAdminMenu("Cloud Storage")
	ctx.RegisterAdminRoute("GET", "/", p.handleIndex)
	ctx.RegisterAdminRoute("POST", "/save", p.handleSave)
	ctx.RegisterAdminRoute("POST", "/test", p.handleTest)
	if ctx.Media != nil {
		ctx.Media.SetStorageDriver(p)
	}
	return nil
}

func (p *CloudStoragePlugin) Shutdown() error {
	if p.ctx != nil && p.ctx.Media != nil {
		p.ctx.Media.SetStorageDriver(nil)
	}
	return nil
}

func (p *CloudStoragePlugin) isConfigured(cfg S3Config) bool {
	return strings.TrimSpace(cfg.Endpoint) != "" &&
		strings.TrimSpace(cfg.Bucket) != "" &&
		strings.TrimSpace(cfg.AccessKey) != "" &&
		strings.TrimSpace(cfg.SecretKey) != ""
}

func (p *CloudStoragePlugin) newClient(cfg S3Config) *S3Client {
	client := NewS3Client(cfg)
	if p.TestHTTPClient != nil {
		client.HTTPClient = p.TestHTTPClient
	}
	return client
}

// Put implements media.RemoteStorageDriver. If S3 credentials are not configured yet, it returns ("", nil)
// so media.Service seamlessly falls back to local disk storage.
func (p *CloudStoragePlugin) Put(relPath, contentType string, data []byte) (string, error) {
	if p.ctx == nil || p.ctx.Site == nil {
		return "", nil
	}
	cfg := p.loadConfig()
	if !p.isConfigured(cfg) {
		return "", nil
	}
	key := strings.TrimLeft(relPath, "/")
	client := p.newClient(cfg)
	if err := client.PutObject(key, contentType, data); err != nil {
		return "", err
	}
	if pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"); pub != "" {
		return pub + "/" + key, nil
	}
	return client.objectURL(key)
}

// Delete implements media.RemoteStorageDriver, best-effort deleting an offloaded object from S3/R2.
func (p *CloudStoragePlugin) Delete(storedPath string) error {
	if p.ctx == nil || p.ctx.Site == nil {
		return nil
	}
	cfg := p.loadConfig()
	if !p.isConfigured(cfg) {
		return nil
	}
	key := p.extractKey(cfg, storedPath)
	if key == "" {
		return nil
	}
	return p.newClient(cfg).DeleteObject(key)
}

func (p *CloudStoragePlugin) extractKey(cfg S3Config, storedPath string) string {
	storedPath = strings.TrimSpace(storedPath)
	if storedPath == "" {
		return ""
	}
	if pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"); pub != "" {
		if strings.HasPrefix(storedPath, pub+"/") {
			return strings.TrimLeft(strings.TrimPrefix(storedPath, pub+"/"), "/")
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
	if !strings.HasPrefix(clean, "uploads/") {
		return "uploads/" + clean
	}
	return clean
}

func (p *CloudStoragePlugin) loadConfig() S3Config {
	s := p.ctx.Site
	return S3Config{
		Endpoint:  s.GetString("plugin.cloud-storage.endpoint", ""),
		Region:    s.GetString("plugin.cloud-storage.region", "auto"),
		Bucket:    s.GetString("plugin.cloud-storage.bucket", ""),
		AccessKey: s.GetString("plugin.cloud-storage.access_key", ""),
		SecretKey: s.GetString("plugin.cloud-storage.secret_key", ""),
		PublicURL: s.GetString("plugin.cloud-storage.public_url", ""),
		PathStyle: s.GetString("plugin.cloud-storage.path_style", "1") == "1",
	}
}

func (p *CloudStoragePlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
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

	statusNote := tr("native.cloud-storage.instructions", "Configure endpoint, bucket, and keys below to automatically offload new media uploads to S3/R2 (falls back to local disk when blank).")
	if p.isConfigured(cfg) {
		statusNote = tr("native.cloud-storage.active", "Active bucket:") + " " + html.EscapeString(cfg.Bucket)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}
h2{margin:0 0 14px;font-size:18px}label{display:block;font-size:13px;font-weight:600;margin:10px 0 4px}
input[type=text],input[type=url],input[type=password]{width:100%%;max-width:480px;padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:14px}
button{margin-top:14px;background:#0f172a;color:#fff;border:0;padding:9px 16px;border-radius:6px;cursor:pointer;font-size:13px}
.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.err{background:#fee2e2;color:#991b1b;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.note{font-size:12px;color:#475569;margin:0 0 14px}
</style></head><body><h2>%s</h2><p class="note">%s</p>%s
<form method="post" action="%s/save">
<input type="hidden" name="_csrf_token" value="%s">
<label>%s</label><input type="url" name="endpoint" value="%s" placeholder="https://&lt;account&gt;.r2.cloudflarestorage.com">
<label>%s</label><input type="text" name="region" value="%s" placeholder="%s">
<label>%s</label><input type="text" name="bucket" value="%s" placeholder="typedock-media">
<label>%s</label><input type="text" name="access_key" value="%s">
<label>%s</label><input type="password" name="secret_key" value="%s">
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
		tr("native.cloud-storage.access_key", "Access Key ID"),
		html.EscapeString(cfg.AccessKey),
		tr("native.cloud-storage.secret_key", "Secret Access Key"),
		html.EscapeString(cfg.SecretKey),
		tr("native.cloud-storage.public_url", "Public CDN URL (optional)"),
		html.EscapeString(cfg.PublicURL),
		checked,
		tr("native.cloud-storage.path_style", "Use Path-Style URLs (recommended for R2 / MinIO)"),
		tr("native.cloud-storage.save", "Save Configuration"),
		html.EscapeString(base),
		csrf,
		tr("native.cloud-storage.test", "Test Bucket Connection"))
}

func (p *CloudStoragePlugin) handleSave(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/cloud-storage/_frame/")
	_ = p.ctx.Site.Set("plugin.cloud-storage.endpoint", strings.TrimSpace(r.FormValue("endpoint")), "plugin:cloud-storage")
	_ = p.ctx.Site.Set("plugin.cloud-storage.region", strings.TrimSpace(r.FormValue("region")), "plugin:cloud-storage")
	_ = p.ctx.Site.Set("plugin.cloud-storage.bucket", strings.TrimSpace(r.FormValue("bucket")), "plugin:cloud-storage")
	_ = p.ctx.Site.Set("plugin.cloud-storage.access_key", strings.TrimSpace(r.FormValue("access_key")), "plugin:cloud-storage")
	_ = p.ctx.Site.Set("plugin.cloud-storage.secret_key", strings.TrimSpace(r.FormValue("secret_key")), "plugin:cloud-storage")
	_ = p.ctx.Site.Set("plugin.cloud-storage.public_url", strings.TrimSpace(r.FormValue("public_url")), "plugin:cloud-storage")
	ps := "0"
	if r.FormValue("path_style") == "1" {
		ps = "1"
	}
	_ = p.ctx.Site.Set("plugin.cloud-storage.path_style", ps, "plugin:cloud-storage")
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
