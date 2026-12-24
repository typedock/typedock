package core

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/fcgi"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

type ctxKey int

const (
	ctxKeyBasePath ctxKey = iota + 1
	ctxKeyCSP
)

var (
	trustedProxyMu     sync.RWMutex
	trustedProxyMode   string // "", "none", "*", or "cidr"
	trustedProxyNets   []*net.IPNet
	trustedProxySingle []net.IP
)

// ConfigureTrustedProxies configures which reverse-proxy peer IPs/CIDRs are allowed to supply
// X-Forwarded-For, X-Real-IP, CF-Connecting-IP, X-Forwarded-Proto, X-Forwarded-Ssl, and Cf-Visitor.
//   - empty slice (default): trusts FastCGI/CGI gateway and loopback/private proxy peers only.
//   - ["none"]: never trusts forwarded proxy headers.
//   - ["*"]: trusts all proxy peers (explicit opt-in).
//   - ["127.0.0.1/8", "10.0.0.0/8", ...]: trusts only matching CIDRs or exact IPs.
func ConfigureTrustedProxies(entries []string) {
	trustedProxyMu.Lock()
	defer trustedProxyMu.Unlock()

	trustedProxyMode = ""
	trustedProxyNets = nil
	trustedProxySingle = nil
	if len(entries) == 0 {
		return
	}
	for _, raw := range entries {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		if strings.EqualFold(e, "none") {
			trustedProxyMode = "none"
			trustedProxyNets = nil
			trustedProxySingle = nil
			return
		}
		if e == "*" {
			trustedProxyMode = "*"
			return
		}
		if strings.EqualFold(e, "private") {
			trustedProxyMode = ""
			trustedProxyNets = nil
			trustedProxySingle = nil
			return
		}
		if strings.Contains(e, "/") {
			if _, ipNet, err := net.ParseCIDR(e); err == nil {
				trustedProxyNets = append(trustedProxyNets, ipNet)
				trustedProxyMode = "cidr"
			}
		} else if ip := net.ParseIP(e); ip != nil {
			trustedProxySingle = append(trustedProxySingle, ip)
			trustedProxyMode = "cidr"
		}
	}
}

func isTrustedProxyPeer(r *http.Request) bool {
	if r == nil {
		return false
	}
	// Under Apache FastCGI / CGI, the web server itself is the trusted front-end gateway.
	if IsFastCGI() || IsCGI() {
		return true
	}

	trustedProxyMu.RLock()
	mode := trustedProxyMode
	nets := trustedProxyNets
	singles := trustedProxySingle
	trustedProxyMu.RUnlock()

	if mode == "none" {
		return false
	}
	if mode == "*" {
		return true
	}

	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && h != "" {
		host = h
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}

	if mode == "cidr" {
		for _, s := range singles {
			if s.Equal(ip) {
				return true
			}
		}
		for _, n := range nets {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	}

	// Default mode: trust only loopback and RFC 1918 / ULA private reverse-proxy peers
	// (e.g. local Nginx/Caddy/Docker bridge), preventing public clients from spoofing headers.
	return ip.IsLoopback() || ip.IsPrivate()
}

// IsCGI returns true when launched as a standard CGI script (RFC 3875),
// i.e. GATEWAY_INTERFACE="CGI/..." is set in the process environment.
// Under FastCGI (spec §2.3 & §6.2), GATEWAY_INTERFACE is sent per-request
// inside FCGI_PARAMS rather than in the worker's startup environment.
func IsCGI() bool {
	gw := strings.ToUpper(strings.TrimSpace(os.Getenv("GATEWAY_INTERFACE")))
	return strings.HasPrefix(gw, "CGI/")
}

// IsFastCGI returns true when os.Stdin (FD 0) is an unconnected listening socket
// (e.g. spawned by Apache mod_fcgid) and the process was not invoked as CGI.
func IsFastCGI() bool {
	if IsCGI() {
		return false
	}
	return stdinIsListeningSocket()
}

func requestEnv(r *http.Request, key string) string {
	if r != nil {
		if env := fcgi.ProcessEnv(r); len(env) > 0 {
			if v := env[key]; v != "" {
				return v
			}
		}
	}
	if IsCGI() {
		return os.Getenv(key)
	}
	return ""
}

// NormalizeBasePath cleans a base path so root is "" and subdirectories are "/sub" (no trailing slash).
func NormalizeBasePath(bp string) string {
	bp = strings.TrimSpace(bp)
	if bp == "" || bp == "/" {
		return ""
	}
	bp = path.Clean("/" + bp)
	if bp == "/" {
		return ""
	}
	return strings.TrimRight(bp, "/")
}

// DetectBasePath determines the URL base path for the request.
// Priority:
//  1. Explicitly configured base path (APP_BASE_PATH)
//  2. FastCGI/CGI DOCUMENT_ROOT + SCRIPT_FILENAME diff (e.g., shared hosting subdirectory deployment)
//  3. FastCGI/CGI SCRIPT_NAME directory when script ends with .fcgi or .cgi
func DetectBasePath(r *http.Request, configured string) string {
	if configured != "" {
		return NormalizeBasePath(configured)
	}

	docRoot := strings.TrimRight(filepath.ToSlash(requestEnv(r, "DOCUMENT_ROOT")), "/")
	scriptFile := filepath.ToSlash(requestEnv(r, "SCRIPT_FILENAME"))
	if docRoot != "" && scriptFile != "" && strings.HasPrefix(scriptFile, docRoot+"/") {
		rel := strings.TrimPrefix(scriptFile, docRoot)
		dir := path.Dir(rel)
		if dir != "/" && dir != "." {
			return NormalizeBasePath(dir)
		}
		return ""
	}

	scriptName := requestEnv(r, "SCRIPT_NAME")
	if strings.HasSuffix(scriptName, ".fcgi") || strings.HasSuffix(scriptName, ".cgi") {
		dir := path.Dir(scriptName)
		if dir != "/" && dir != "." {
			return NormalizeBasePath(dir)
		}
	}
	return ""
}

// WithBasePath attaches the detected base path to ctx.
func WithBasePath(ctx context.Context, basePath string) context.Context {
	return context.WithValue(ctx, ctxKeyBasePath, NormalizeBasePath(basePath))
}

// BasePath retrieves the base path from ctx ("" for root, "/blog" for subdirectory).
func BasePath(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyBasePath).(string); ok {
		return v
	}
	return ""
}

// URL joins basePath from ctx with a root-relative path (e.g. "/admin/posts").
func URL(ctx context.Context, p string) string {
	bp := BasePath(ctx)
	if p == "" {
		if bp == "" {
			return "/"
		}
		return bp + "/"
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "//") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if bp == "" {
		return p
	}
	if p == "/" {
		return bp + "/"
	}
	return bp + p
}

// IsHTTPS accurately detects HTTPS behind TLS, trusted reverse proxies, FastCGI, and CGI.
func IsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if v := requestEnv(r, "HTTPS"); strings.EqualFold(v, "on") || v == "1" {
		return true
	}
	if strings.EqualFold(requestEnv(r, "REQUEST_SCHEME"), "https") {
		return true
	}
	if !isTrustedProxyPeer(r) {
		return false
	}
	if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}
	if strings.EqualFold(r.Header.Get("X-Forwarded-Ssl"), "on") {
		return true
	}
	if cfv := r.Header.Get("Cf-Visitor"); cfv != "" {
		var parsed struct {
			Scheme string `json:"scheme"`
		}
		if json.Unmarshal([]byte(cfv), &parsed) == nil && strings.EqualFold(parsed.Scheme, "https") {
			return true
		}
	}
	return false
}

// AuthorizationHeader retrieves the Authorization header, falling back to Apache FastCGI/CGI
// environment variables HTTP_AUTHORIZATION and REDIRECT_HTTP_AUTHORIZATION.
func AuthorizationHeader(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		return h
	}
	if h := requestEnv(r, "HTTP_AUTHORIZATION"); h != "" {
		return h
	}
	if h := requestEnv(r, "REDIRECT_HTTP_AUTHORIZATION"); h != "" {
		return h
	}
	return ""
}

// ClientIP extracts the client IP address, honoring forwarded proxy headers ONLY when
// the request originates from a trusted reverse proxy or FastCGI/CGI gateway.
func ClientIP(r *http.Request) string {
	if isTrustedProxyPeer(r) {
		if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" && net.ParseIP(ip) != nil {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if first := strings.TrimSpace(parts[0]); first != "" && net.ParseIP(first) != nil {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" && net.ParseIP(xri) != nil {
			return xri
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

// RequestOrigin returns "https://example.com" or "http://localhost:8080".
func RequestOrigin(r *http.Request) string {
	scheme := "http"
	if IsHTTPS(r) {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + host
}
