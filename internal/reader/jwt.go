package reader

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/core"
)

// VerifyJWTOptions configures signature and claim validation for VerifyJWT.
type VerifyJWTOptions struct {
	AllowedAlgorithms []string
	Secret            string // Shared secret for HS256
	PublicKeyPEM      string // PEM-encoded public key for EdDSA / ES256 / RS256
	JWKSURL           string // Remote JWKS endpoint URL
	Issuer            string // Expected "iss" claim (optional)
	Audience          string // Expected "aud" claim (optional)
	ClockSkewSec      int    // Allowed clock skew in seconds (default 60)
}

// VerifiedJWT holds the parsed header and claims of a verified JWS/JWT token.
type VerifiedJWT struct {
	Header map[string]any `json:"header"`
	Claims map[string]any `json:"claims"`
}

// JWKSFetcher caches remote JWKS keysets in memory with bounded size and rate-limited refresh on unknown kid.
type JWKSFetcher struct {
	Client          *http.Client
	CacheTTL        time.Duration
	RefreshCooldown time.Duration
	MaxEndpoints    int

	mu    sync.Mutex
	cache map[string]*jwksCacheEntry
}

type jwksCacheEntry struct {
	keys        map[string]crypto.PublicKey // keyed by kid ("" if single keyless entry)
	fallbackKey crypto.PublicKey
	fetchedAt   time.Time
	expiresAt   time.Time
}

type jwkDocument struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// NewJWKSFetcher constructs a safe JWKS fetcher with SSRF-protected HTTP client and 5m cache TTL.
func NewJWKSFetcher(client *http.Client) *JWKSFetcher {
	if client == nil {
		client = core.NewSafeHTTPClient(5 * time.Second)
	}
	return &JWKSFetcher{
		Client:          client,
		CacheTTL:        5 * time.Minute,
		RefreshCooldown: 10 * time.Second,
		MaxEndpoints:    64,
		cache:           make(map[string]*jwksCacheEntry),
	}
}

// VerifyJWT validates a compact JWS/JWT token using Go standard library crypto primitives.
func VerifyJWT(ctx context.Context, token string, opts VerifyJWTOptions, jwks *JWKSFetcher) (*VerifiedJWT, error) {
	token = strings.TrimSpace(token)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid jwt format")
	}

	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("decode jwt header: %w", err)
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("decode jwt payload: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("decode jwt signature: %w", err)
	}

	var header map[string]any
	if err := json.Unmarshal(rawHeader, &header); err != nil {
		return nil, fmt.Errorf("parse jwt header: %w", err)
	}
	alg, _ := header["alg"].(string)
	alg = strings.TrimSpace(alg)
	if alg == "" || strings.EqualFold(alg, "none") {
		return nil, errors.New("jwt algorithm is missing or disallowed")
	}
	if !isSupportedJWTAlg(alg) {
		return nil, fmt.Errorf("unsupported jwt algorithm %q", alg)
	}
	if len(opts.AllowedAlgorithms) > 0 && !containsExact(opts.AllowedAlgorithms, alg) {
		return nil, fmt.Errorf("jwt algorithm %q is not allowed", alg)
	}

	signingInput := []byte(parts[0] + "." + parts[1])
	if err := verifyJWTSignature(ctx, alg, header, signingInput, sig, opts, jwks); err != nil {
		return nil, err
	}

	var claims map[string]any
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return nil, fmt.Errorf("parse jwt claims: %w", err)
	}

	if err := validateStandardClaims(claims, opts, time.Now()); err != nil {
		return nil, err
	}

	return &VerifiedJWT{
		Header: header,
		Claims: claims,
	}, nil
}

func isSupportedJWTAlg(alg string) bool {
	switch alg {
	case "HS256", "EdDSA", "ES256", "RS256":
		return true
	default:
		return false
	}
}

func verifyJWTSignature(ctx context.Context, alg string, header map[string]any, signingInput, sig []byte, opts VerifyJWTOptions, jwks *JWKSFetcher) error {
	// Enforce strict key-type separation to prevent HS256/asymmetric key confusion attacks.
	if alg == "HS256" {
		if opts.Secret == "" {
			return errors.New("HS256 requires a shared secret")
		}
		if opts.PublicKeyPEM != "" || opts.JWKSURL != "" {
			return errors.New("HS256 cannot be used with asymmetric key options")
		}
		mac := hmac.New(sha256.New, []byte(opts.Secret))
		mac.Write(signingInput)
		expected := mac.Sum(nil)
		if !hmac.Equal(sig, expected) {
			return errors.New("invalid jwt signature")
		}
		return nil
	}

	var pub crypto.PublicKey
	var err error
	switch {
	case strings.TrimSpace(opts.PublicKeyPEM) != "":
		pub, err = parsePublicKeyPEM(opts.PublicKeyPEM)
	case strings.TrimSpace(opts.JWKSURL) != "":
		if jwks == nil {
			jwks = NewJWKSFetcher(nil)
		}
		kid, _ := header["kid"].(string)
		pub, err = jwks.LookupKey(ctx, strings.TrimSpace(opts.JWKSURL), strings.TrimSpace(kid))
	default:
		return fmt.Errorf("%s requires public_key or jwks_url", alg)
	}
	if err != nil {
		return err
	}

	switch alg {
	case "EdDSA":
		edKey, ok := pub.(ed25519.PublicKey)
		if !ok {
			return errors.New("public key is not Ed25519")
		}
		if !ed25519.Verify(edKey, signingInput, sig) {
			return errors.New("invalid jwt signature")
		}
		return nil
	case "ES256":
		ecKey, ok := pub.(*ecdsa.PublicKey)
		if !ok || ecKey.Curve != elliptic.P256() {
			return errors.New("public key is not ECDSA P-256")
		}
		// JWS ES256 signature is fixed 64-byte IEEE P1363 (r || s)
		if len(sig) != 64 {
			return errors.New("invalid ES256 signature length")
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		sum := sha256.Sum256(signingInput)
		if !ecdsa.Verify(ecKey, sum[:], r, s) {
			return errors.New("invalid jwt signature")
		}
		return nil
	case "RS256":
		rsaKey, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("public key is not RSA")
		}
		sum := sha256.Sum256(signingInput)
		if err := rsa.VerifyPKCS1v15(rsaKey, crypto.SHA256, sum[:], sig); err != nil {
			return errors.New("invalid jwt signature")
		}
		return nil
	default:
		return fmt.Errorf("unsupported jwt algorithm %q", alg)
	}
}

func validateStandardClaims(claims map[string]any, opts VerifyJWTOptions, now time.Time) error {
	skew := time.Duration(opts.ClockSkewSec) * time.Second
	if opts.ClockSkewSec == 0 {
		skew = 60 * time.Second
	}
	if skew < 0 {
		skew = 0
	}
	nowUnix := now.Unix()

	if expRaw, exists := claims["exp"]; exists {
		exp, ok := numericClaim(expRaw)
		if !ok {
			return errors.New("invalid exp claim")
		}
		if nowUnix > exp+int64(skew.Seconds()) {
			return errors.New("jwt expired")
		}
	}
	if nbfRaw, exists := claims["nbf"]; exists {
		nbf, ok := numericClaim(nbfRaw)
		if !ok {
			return errors.New("invalid nbf claim")
		}
		if nowUnix+int64(skew.Seconds()) < nbf {
			return errors.New("jwt not yet valid")
		}
	}
	if strings.TrimSpace(opts.Issuer) != "" {
		iss, _ := claims["iss"].(string)
		if iss != strings.TrimSpace(opts.Issuer) {
			return errors.New("jwt issuer mismatch")
		}
	}
	if strings.TrimSpace(opts.Audience) != "" {
		if !audienceMatches(claims["aud"], strings.TrimSpace(opts.Audience)) {
			return errors.New("jwt audience mismatch")
		}
	}
	return nil
}

func numericClaim(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func audienceMatches(raw any, want string) bool {
	switch a := raw.(type) {
	case string:
		return a == want
	case []any:
		for _, item := range a {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	case []string:
		return containsExact(a, want)
	}
	return false
}

func parsePublicKeyPEM(pemStr string) (crypto.PublicKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemStr)))
	if block == nil {
		return nil, errors.New("invalid PEM public key")
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		return pub, nil
	}
	if rsaPub, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return rsaPub, nil
	}
	if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
		return cert.PublicKey, nil
	}
	return nil, errors.New("unsupported PEM public key format")
}

// LookupKey fetches or returns a cached public key from a JWKS URL.
// On an unknown kid, it performs at most one rate-limited refresh per RefreshCooldown.
func (f *JWKSFetcher) LookupKey(ctx context.Context, jwksURL, kid string) (crypto.PublicKey, error) {
	now := time.Now()
	f.mu.Lock()
	entry := f.cache[jwksURL]
	if entry != nil && now.Before(entry.expiresAt) {
		if key := selectKeyFromEntry(entry, kid); key != nil {
			f.mu.Unlock()
			return key, nil
		}
		// Unknown kid: throttle forced re-fetch to prevent DoS against the JWKS origin.
		if now.Sub(entry.fetchedAt) < f.RefreshCooldown {
			f.mu.Unlock()
			return nil, fmt.Errorf("jwks key %q not found", kid)
		}
	}
	f.mu.Unlock()

	fresh, err := f.fetch(ctx, jwksURL)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	if f.MaxEndpoints > 0 && len(f.cache) >= f.MaxEndpoints {
		clear(f.cache)
	}
	f.cache[jwksURL] = fresh
	f.mu.Unlock()

	key := selectKeyFromEntry(fresh, kid)
	if key == nil {
		return nil, fmt.Errorf("jwks key %q not found", kid)
	}
	return key, nil
}

func selectKeyFromEntry(entry *jwksCacheEntry, kid string) crypto.PublicKey {
	if entry == nil {
		return nil
	}
	if kid != "" {
		return entry.keys[kid]
	}
	if entry.fallbackKey != nil {
		return entry.fallbackKey
	}
	if len(entry.keys) == 1 {
		for _, k := range entry.keys {
			return k
		}
	}
	return nil
}

func (f *JWKSFetcher) fetch(ctx context.Context, jwksURL string) (*jwksCacheEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build jwks request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	client := f.Client
	if client == nil {
		client = core.NewSafeHTTPClient(5 * time.Second)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch jwks: %w", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Debug("close jwks response body failed", "err", cerr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, fmt.Errorf("read jwks: %w", err)
	}
	var doc jwkDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parse jwks: %w", err)
	}

	keys := make(map[string]crypto.PublicKey, len(doc.Keys))
	var fallback crypto.PublicKey
	for _, jk := range doc.Keys {
		if jk.Use != "" && jk.Use != "sig" {
			continue
		}
		pub, err := parseJWKPublicKey(jk)
		if err != nil {
			continue
		}
		if jk.Kid != "" {
			keys[jk.Kid] = pub
		} else if fallback == nil {
			fallback = pub
		}
	}
	if len(keys) == 0 && fallback == nil {
		return nil, errors.New("jwks contained no usable signing keys")
	}

	now := time.Now()
	ttl := f.CacheTTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &jwksCacheEntry{
		keys:        keys,
		fallbackKey: fallback,
		fetchedAt:   now,
		expiresAt:   now.Add(ttl),
	}, nil
}

func parseJWKPublicKey(jk jwkKey) (crypto.PublicKey, error) {
	switch jk.Kty {
	case "OKP":
		if jk.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported OKP curve %q", jk.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(jk.X)
		if err != nil || len(xb) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Ed25519 JWK")
		}
		return ed25519.PublicKey(xb), nil
	case "EC":
		if jk.Crv != "P-256" {
			return nil, fmt.Errorf("unsupported EC curve %q", jk.Crv)
		}
		xb, err1 := base64.RawURLEncoding.DecodeString(jk.X)
		yb, err2 := base64.RawURLEncoding.DecodeString(jk.Y)
		if err1 != nil || err2 != nil || len(xb) == 0 || len(yb) == 0 || len(xb) > 32 || len(yb) > 32 {
			return nil, errors.New("invalid EC JWK")
		}
		uncompressed := make([]byte, 65)
		uncompressed[0] = 0x04
		copy(uncompressed[1+(32-len(xb)):33], xb)
		copy(uncompressed[33+(32-len(yb)):65], yb)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
		if err != nil {
			return nil, errors.New("EC JWK point not on P-256 curve")
		}
		return pub, nil
	case "RSA":
		nb, err1 := base64.RawURLEncoding.DecodeString(jk.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(jk.E)
		if err1 != nil || err2 != nil || len(nb) == 0 || len(eb) == 0 {
			return nil, errors.New("invalid RSA JWK")
		}
		eVal := new(big.Int).SetBytes(eb)
		if !eVal.IsInt64() || eVal.Int64() < 3 {
			return nil, errors.New("invalid RSA exponent")
		}
		return &rsa.PublicKey{
			N: new(big.Int).SetBytes(nb),
			E: int(eVal.Int64()),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported JWK kty %q", jk.Kty)
	}
}

func containsExact(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
