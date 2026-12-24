package core

import (
	"fmt"
	"net/url"
	"strings"
)

// StatelessValidationMode controls which settings are required when validating stateless configuration.
type StatelessValidationMode int

const (
	// StatelessValidateWeb validates full web runtime requirements (DB, secrets, object storage, media base URL).
	StatelessValidateWeb StatelessValidationMode = iota
	// StatelessValidateInitCLI validates minimal requirements for init-only CLI commands (migrate, seed).
	StatelessValidateInitCLI
	// StatelessValidateWorkerCLI validates requirements for worker/state CLI commands (queue-work, apply, check, etc.).
	StatelessValidateWorkerCLI
)

// NormalizeMediaBaseURL validates and normalizes TYPEDOCK_MEDIA_BASE_URL.
// Empty input returns ("", nil). Non-empty values must be valid HTTP(S) URLs without
// credentials, query strings, or fragments. In production (appEnv != "development" && != "test"),
// HTTPS is required.
func NormalizeMediaBaseURL(raw, appEnv string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid TYPEDOCK_MEDIA_BASE_URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("TYPEDOCK_MEDIA_BASE_URL must use http or https scheme")
	}
	envLower := strings.ToLower(strings.TrimSpace(appEnv))
	isNonProd := envLower == "development" || envLower == "dev" || envLower == "local" || envLower == "test"
	if !isNonProd && scheme != "https" {
		return "", fmt.Errorf("TYPEDOCK_MEDIA_BASE_URL must use https in %s environment", appEnv)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("TYPEDOCK_MEDIA_BASE_URL must include a hostname")
	}
	if u.User != nil {
		return "", fmt.Errorf("TYPEDOCK_MEDIA_BASE_URL must not contain credentials")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("TYPEDOCK_MEDIA_BASE_URL must not contain query parameters")
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("TYPEDOCK_MEDIA_BASE_URL must not contain a fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// MediaPublicURL resolves a public URL for a site-managed relative media or asset path
// (e.g. "/uploads/2026/12/a.webp" or "/assets/themes/mytheme/hash/main.css").
// When mediaBaseURL is configured, it is always preferred and basePath is NOT duplicated.
// Otherwise, basePath is prepended once.
func MediaPublicURL(mediaBaseURL, basePath, relPath string) string {
	rel := strings.TrimSpace(relPath)
	if rel == "" {
		return ""
	}
	if strings.HasPrefix(rel, "http://") || strings.HasPrefix(rel, "https://") {
		return rel
	}
	if !strings.HasPrefix(rel, "/") {
		rel = "/" + rel
	}
	if base := strings.TrimRight(strings.TrimSpace(mediaBaseURL), "/"); base != "" {
		return base + rel
	}
	bp := NormalizeBasePath(basePath)
	if bp == "" {
		return rel
	}
	if rel == bp || strings.HasPrefix(rel, bp+"/") {
		return rel
	}
	return bp + rel
}

// AbsolutePublicURL resolves an absolute URL for feeds, OGP, or external consumers.
// If mediaBaseURL is set, MediaPublicURL already returns an absolute URL.
// Otherwise, appURL is prepended to the basePath-resolved path when available.
func AbsolutePublicURL(appURL, mediaBaseURL, basePath, relPath string) string {
	u := MediaPublicURL(mediaBaseURL, basePath, relPath)
	if u == "" || strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	origin := strings.TrimRight(strings.TrimSpace(appURL), "/")
	if origin == "" {
		return u
	}
	bp := NormalizeBasePath(basePath)
	if bp != "" && strings.HasSuffix(origin, bp) {
		origin = strings.TrimSuffix(origin, bp)
	}
	return origin + u
}

// ParseMediaURI parses gs://bucket/prefix or s3://bucket/prefix into scheme, bucket, and normalized prefix.
func ParseMediaURI(raw string) (scheme, bucket, prefix string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", fmt.Errorf("TYPEDOCK_MEDIA_URI is required in stateless mode")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid TYPEDOCK_MEDIA_URI: %w", err)
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "gs" && scheme != "s3" {
		return "", "", "", fmt.Errorf("unsupported TYPEDOCK_MEDIA_URI scheme %q (expected gs:// or s3://)", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", "", fmt.Errorf("TYPEDOCK_MEDIA_URI must not contain credentials, query parameters, or fragments")
	}
	bucket = strings.TrimSpace(u.Host)
	if bucket == "" || strings.ContainsAny(bucket, "/\\ \t\r\n") || strings.Contains(bucket, "..") {
		return "", "", "", fmt.Errorf("invalid bucket in TYPEDOCK_MEDIA_URI")
	}
	p := strings.Trim(strings.ReplaceAll(u.Path, `\`, "/"), "/")
	if p != "" {
		parts := strings.Split(p, "/")
		clean := make([]string, 0, len(parts))
		for _, seg := range parts {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			if seg == "." || seg == ".." {
				return "", "", "", fmt.Errorf("invalid path traversal segment in TYPEDOCK_MEDIA_URI")
			}
			clean = append(clean, seg)
		}
		prefix = strings.Join(clean, "/")
	}
	return scheme, bucket, prefix, nil
}
