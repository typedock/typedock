package registry

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/pkgstore"
	"github.com/typedock/typedock/internal/update"
)

const verifiedStateOptionKey = "registry.verified_state"

//go:embed registry_keyring.json
var embeddedRegistryKeyringJSON []byte

// DefaultRegistryPublicKeysCSV holds optional comma/newline-separated hybrid public keys
// injected at build time for the official plugin registry (distinct from release update keys):
//
//	-ldflags "-X github.com/typedock/typedock/internal/registry.DefaultRegistryPublicKeysCSV=tdpk1:..."
var DefaultRegistryPublicKeysCSV = ""

var (
	// ErrNoTrustedRegistryKeys indicates no registry signing public keys are configured (fail-closed).
	ErrNoTrustedRegistryKeys = errors.New("no trusted plugin registry public keys are configured")
	// ErrCatalogExpired indicates the signed catalog's expires_at timestamp has passed.
	ErrCatalogExpired = errors.New("registry catalog has expired")
	// ErrCatalogRollback indicates a catalog generation regression or mismatched content for the same generation.
	ErrCatalogRollback = errors.New("registry catalog rollback or content mismatch detected")
	// ErrInvalidSignature indicates the detached Ed25519+ML-DSA-65 signature failed verification.
	ErrInvalidSignature = errors.New("registry catalog signature verification failed")
)

// VerifiedState persists the highest verified catalog generation and content hash in site_options
// so rollback protection survives restarts.
type VerifiedState struct {
	RegistryID    string `json:"registry_id"`
	Generation    uint64 `json:"generation"`
	CatalogSHA256 string `json:"catalog_sha256"`
	VerifiedAt    string `json:"verified_at"`
}

// VerifiedCatalog wraps a verified CatalogV2 together with its verification metadata.
type VerifiedCatalog struct {
	Catalog       *CatalogV2
	CatalogSHA256 string
	MatchedKeyID  string
	IssuedAt      time.Time
	ExpiresAt     time.Time
	FetchedAt     time.Time
}

// Client fetches, verifies, caches, and downloads signed plugin packages from the official registry.
type Client struct {
	BaseURL           string
	TrustedKeys       []string
	Site              *content.SiteService
	HTTPClient        *http.Client
	CacheTTL          time.Duration
	Now               func() time.Time
	AllowInsecureHTTP bool // test-only; production clients enforce HTTPS

	cacheMu sync.RWMutex
	cached  *VerifiedCatalog
}

// ResolveRegistryPublicKeys resolves registry-only trusted hybrid public keys in fail-closed fashion.
// It NEVER reads release_keyring.json or UPDATE_PUBLIC_KEY(S).
func ResolveRegistryPublicKeys(cfg *core.Config, explicitKeys ...string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		for _, k := range update.SplitPublicKeys(raw) {
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}

	for _, k := range explicitKeys {
		add(k)
	}
	if len(out) > 0 {
		if err := validateRegistryPublicKeys(out); err != nil {
			return nil, err
		}
		return out, nil
	}
	if cfg != nil {
		for _, k := range cfg.RegistryPublicKeys {
			add(k)
		}
	}
	if len(out) > 0 {
		if err := validateRegistryPublicKeys(out); err != nil {
			return nil, err
		}
		return out, nil
	}

	add(DefaultRegistryPublicKeysCSV)
	kr, err := update.ParseReleaseKeyring(embeddedRegistryKeyringJSON)
	if err != nil {
		return nil, fmt.Errorf("load embedded registry keyring: %w", err)
	}
	for _, entry := range kr.Keys {
		add(entry.PublicKey)
	}
	if err := validateRegistryPublicKeys(out); err != nil {
		return nil, err
	}
	return out, nil
}

func validateRegistryPublicKeys(keys []string) error {
	for i, k := range keys {
		if _, err := update.ParseHybridPublicKey(k); err != nil {
			return fmt.Errorf("invalid trusted registry public key[%d]: %w", i, err)
		}
	}
	return nil
}

// NewClientFromConfig constructs a registry Client from TypeDock Config and SiteService.
func NewClientFromConfig(cfg *core.Config, site *content.SiteService) (*Client, error) {
	keys, err := ResolveRegistryPublicKeys(cfg)
	if err != nil {
		return nil, err
	}
	baseURL := DefaultRegistryBaseURL
	if cfg != nil && strings.TrimSpace(cfg.RegistryURL) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(cfg.RegistryURL), "/")
	}
	return &Client{
		BaseURL:     baseURL,
		TrustedKeys: keys,
		Site:        site,
		HTTPClient:  core.NewSafeHTTPClient(15 * time.Second),
		CacheTTL:    DefaultCatalogCacheTTL,
	}, nil
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Client) cacheTTL() time.Duration {
	if c != nil && c.CacheTTL > 0 {
		return c.CacheTTL
	}
	return DefaultCatalogCacheTTL
}

// InvalidateCache clears the in-memory browse/search cache.
func (c *Client) InvalidateCache() {
	if c == nil {
		return
	}
	c.cacheMu.Lock()
	c.cached = nil
	c.cacheMu.Unlock()
}

// BrowseCatalog returns a verified catalog, reusing an in-memory cache for up to CacheTTL (15m)
// as long as the cached catalog has not expired.
func (c *Client) BrowseCatalog(ctx context.Context) (*VerifiedCatalog, error) {
	now := c.now()
	c.cacheMu.RLock()
	cached := c.cached
	c.cacheMu.RUnlock()
	if cached != nil && now.Sub(cached.FetchedAt) < c.cacheTTL() && !now.After(cached.ExpiresAt) {
		return cached, nil
	}
	return c.FetchLatestCatalog(ctx)
}

// FetchLatestCatalog always contacts the registry (bypassing search cache), verifies the detached
// hybrid signature under RegistryCatalogSignatureContext, checks freshness and monotonic generation
// state persisted in site_options, and updates the local cache.
func (c *Client) FetchLatestCatalog(ctx context.Context) (*VerifiedCatalog, error) {
	if c == nil {
		return nil, errors.New("registry client is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(c.TrustedKeys) == 0 {
		return nil, ErrNoTrustedRegistryKeys
	}
	baseParsed, err := c.parsedBaseURL()
	if err != nil {
		return nil, err
	}

	catalogURL := joinBaseURL(baseParsed, "catalog.json")
	sigURL := joinBaseURL(baseParsed, "catalog.json.sig")

	rawCatalog, err := c.fetchBytes(ctx, baseParsed, catalogURL, MaxCatalogBytes)
	if err != nil {
		return nil, fmt.Errorf("fetch registry catalog: %w", err)
	}
	rawSig, err := c.fetchBytes(ctx, baseParsed, sigURL, MaxSignatureBytes)
	if err != nil {
		return nil, fmt.Errorf("fetch registry catalog signature: %w", err)
	}

	keyID, _, err := update.VerifyHybridAnyWithContext(
		c.TrustedKeys,
		update.RegistryCatalogSignatureContext,
		string(rawSig),
		rawCatalog,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}

	var cat CatalogV2
	if err := json.Unmarshal(rawCatalog, &cat); err != nil {
		return nil, fmt.Errorf("parse signed catalog.json: %w", err)
	}
	now := c.now()
	issuedAt, expiresAt, err := cat.Validate(now)
	if err != nil {
		return nil, err
	}

	sum := sha256.Sum256(rawCatalog)
	catSHA := hex.EncodeToString(sum[:])

	if err := c.verifyAndPersistMonotonicState(ctx, cat.RegistryID, cat.Generation, catSHA, now); err != nil {
		return nil, err
	}

	verified := &VerifiedCatalog{
		Catalog:       &cat,
		CatalogSHA256: catSHA,
		MatchedKeyID:  keyID,
		IssuedAt:      issuedAt,
		ExpiresAt:     expiresAt,
		FetchedAt:     now,
	}
	c.cacheMu.Lock()
	if c.cached != nil && c.cached.Catalog != nil && c.cached.Catalog.RegistryID == cat.RegistryID {
		if cat.Generation < c.cached.Catalog.Generation {
			prevGen := c.cached.Catalog.Generation
			c.cacheMu.Unlock()
			return nil, fmt.Errorf("%w: received generation %d older than cached %d", ErrCatalogRollback, cat.Generation, prevGen)
		}
		if cat.Generation == c.cached.Catalog.Generation && c.cached.CatalogSHA256 != "" && c.cached.CatalogSHA256 != catSHA {
			prevSHA := c.cached.CatalogSHA256
			c.cacheMu.Unlock()
			return nil, fmt.Errorf("%w: catalog generation %d content hash changed (%s != %s)", ErrCatalogRollback, cat.Generation, catSHA, prevSHA)
		}
	}
	c.cached = verified
	c.cacheMu.Unlock()
	return verified, nil
}

// DownloadReleaseZip downloads a signed catalog release ZIP from the fixed registry origin,
// rejects cross-host redirects, enforces size limits, and verifies exact byte length and SHA-256.
func (c *Client) DownloadReleaseZip(ctx context.Context, slug string, rel *CatalogRelease) ([]byte, error) {
	if c == nil || rel == nil {
		return nil, errors.New("registry release is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateDownloadPath(rel.DownloadPath, slug); err != nil {
		return nil, err
	}
	if err := validateSHA256Hex(rel.SHA256); err != nil {
		return nil, err
	}
	if rel.Size <= 0 || rel.Size > pkgstore.MaxZipBytes {
		return nil, fmt.Errorf("invalid release size %d", rel.Size)
	}
	baseParsed, err := c.parsedBaseURL()
	if err != nil {
		return nil, err
	}

	dlURL := joinBaseURL(baseParsed, rel.DownloadPath)
	raw, err := c.fetchBytes(ctx, baseParsed, dlURL, pkgstore.MaxZipBytes)
	if err != nil {
		return nil, fmt.Errorf("download plugin archive %s %s: %w", slug, rel.Version, err)
	}
	if int64(len(raw)) != rel.Size {
		return nil, fmt.Errorf("downloaded archive size mismatch for %s %s: got %d bytes, expected %d", slug, rel.Version, len(raw), rel.Size)
	}
	sum := sha256.Sum256(raw)
	gotSHA := hex.EncodeToString(sum[:])
	if gotSHA != rel.SHA256 {
		return nil, fmt.Errorf("downloaded archive SHA-256 mismatch for %s %s: got %s, expected %s", slug, rel.Version, gotSHA, rel.SHA256)
	}
	return raw, nil
}

func (c *Client) parsedBaseURL() (*url.URL, error) {
	raw := strings.TrimSpace(c.BaseURL)
	if raw == "" {
		raw = DefaultRegistryBaseURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid registry base URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(c.AllowInsecureHTTP && scheme == "http") {
		return nil, fmt.Errorf("registry URL must use https:// (got %q)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("registry URL must not embed credentials")
	}
	return u, nil
}

func joinBaseURL(base *url.URL, relPath string) string {
	cp := *base
	cp.Path = strings.TrimRight(base.Path, "/") + "/" + strings.TrimLeft(relPath, "/")
	cp.RawQuery = ""
	cp.Fragment = ""
	return cp.String()
}

func (c *Client) httpClientForOrigin(origin *url.URL) *http.Client {
	base := c.HTTPClient
	if base == nil {
		base = core.NewSafeHTTPClient(15 * time.Second)
	}
	cp := *base
	if cp.Timeout <= 0 {
		cp.Timeout = 15 * time.Second
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if !strings.EqualFold(req.URL.Host, origin.Host) || !strings.EqualFold(req.URL.Scheme, origin.Scheme) {
			return fmt.Errorf("cross-host or scheme downgrade redirect blocked (%s://%s)", req.URL.Scheme, req.URL.Host)
		}
		return nil
	}
	return &cp
}

func (c *Client) fetchBytes(ctx context.Context, origin *url.URL, targetURL string, maxBytes int64) (data []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "TypeDock-RegistryClient/"+core.Version)
	req.Header.Set("Accept", "application/json, application/zip, */*")

	resp, err := c.httpClientForOrigin(origin).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from registry", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("registry response exceeds maximum size (%d bytes)", maxBytes)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if readErr != nil {
		return nil, readErr
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("registry response exceeds maximum size (%d bytes)", maxBytes)
	}
	if len(raw) == 0 {
		return nil, errors.New("empty response from registry")
	}
	return raw, nil
}

func (c *Client) verifyAndPersistMonotonicState(ctx context.Context, registryID string, gen uint64, catalogSHA string, now time.Time) error {
	if c.Site == nil {
		return nil
	}
	const maxAttempts = 12
	for attempt := 0; attempt < maxAttempts; attempt++ {
		c.Site.InvalidateCache()
		raw, existed, err := c.Site.GetRawContext(ctx, verifiedStateOptionKey)
		if err != nil {
			return fmt.Errorf("read %s: %w", verifiedStateOptionKey, err)
		}
		if existed && strings.TrimSpace(raw) != "" {
			var prev VerifiedState
			if err := json.Unmarshal([]byte(raw), &prev); err != nil {
				return fmt.Errorf("parse %s: %w", verifiedStateOptionKey, err)
			}
			if prev.RegistryID == registryID {
				if gen < prev.Generation {
					return fmt.Errorf("%w: received generation %d older than previously verified %d", ErrCatalogRollback, gen, prev.Generation)
				}
				if gen == prev.Generation && prev.CatalogSHA256 != "" && prev.CatalogSHA256 != catalogSHA {
					return fmt.Errorf("%w: catalog generation %d content hash changed (%s != %s)", ErrCatalogRollback, gen, catalogSHA, prev.CatalogSHA256)
				}
				if gen == prev.Generation && prev.CatalogSHA256 == catalogSHA {
					return nil
				}
			}
		}
		next := VerifiedState{
			RegistryID:    registryID,
			Generation:    gen,
			CatalogSHA256: catalogSHA,
			VerifiedAt:    now.UTC().Format(time.RFC3339),
		}
		swapped, err := c.Site.CompareAndSwapOption(ctx, verifiedStateOptionKey, "registry", raw, existed, next)
		if err != nil {
			return fmt.Errorf("persist %s: %w", verifiedStateOptionKey, err)
		}
		if swapped {
			return nil
		}
	}
	return fmt.Errorf("concurrent updates to %s exceeded retry limit", verifiedStateOptionKey)
}
