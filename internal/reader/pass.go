package reader

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

const (
	// PassCookieName stores the HMAC-signed local reader pass (HttpOnly).
	PassCookieName = "td_reader_pass"
	// HintCookieName is a non-HttpOnly flag ("1") so frontend analytics scripts skip
	// /api/reader/me requests for anonymous visitors while keeping the real token HttpOnly.
	HintCookieName = "td_reader_hint"

	maxPassGrants      = 32
	maxPassCookieBytes = 3200
)

// PassGrant records a single granted scope with its expiration and optional passcode generation version.
type PassGrant struct {
	Scope string `json:"s"`
	Exp   int64  `json:"e"`
	Ver   string `json:"v,omitempty"`
}

// PassPayload is the compact JSON stored inside td_reader_pass.
type PassPayload struct {
	Grants     []PassGrant    `json:"g"`
	MemberID   string         `json:"m,omitempty"`
	Nickname   string         `json:"n,omitempty"`
	Attributes map[string]any `json:"a,omitempty"`
}

// PassManager signs and verifies local reader pass cookies using a domain-separated HMAC key.
type PassManager struct {
	key []byte
}

// NewPassManager derives a dedicated reader-pass signing key from the app's session secret.
func NewPassManager(secret string) *PassManager {
	mac := hmac.New(sha256.New, []byte("typedock-reader-pass-v1"))
	mac.Write([]byte(secret))
	return &PassManager{key: mac.Sum(nil)}
}

// Encode serializes and signs payload as "<base64url(json)>.<base64url(hmac)>".
func (pm *PassManager) Encode(p PassPayload) string {
	if pm == nil || len(pm.key) == 0 {
		return ""
	}
	// Trim oldest grants if needed to stay safely below the 4KB browser cookie limit.
	for len(p.Grants) > maxPassGrants {
		p.Grants = p.Grants[len(p.Grants)-maxPassGrants:]
	}
	for {
		raw, err := json.Marshal(p)
		if err != nil {
			return ""
		}
		b64 := base64.RawURLEncoding.EncodeToString(raw)
		sig := pm.sign(b64)
		token := b64 + "." + sig
		if len(token) <= maxPassCookieBytes || len(p.Grants) <= 1 {
			return token
		}
		p.Grants = p.Grants[1:]
	}
}

// Decode verifies the HMAC signature and returns the payload with expired grants pruned.
func (pm *PassManager) Decode(raw string, now time.Time) (PassPayload, bool) {
	if pm == nil || len(pm.key) == 0 {
		return PassPayload{}, false
	}
	raw = strings.TrimSpace(raw)
	dot := strings.IndexByte(raw, '.')
	if dot <= 0 || dot >= len(raw)-1 {
		return PassPayload{}, false
	}
	b64, sig := raw[:dot], raw[dot+1:]
	expected := pm.sign(b64)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return PassPayload{}, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return PassPayload{}, false
	}
	var p PassPayload
	if err := json.Unmarshal(decoded, &p); err != nil {
		return PassPayload{}, false
	}
	nowUnix := now.Unix()
	active := make([]PassGrant, 0, len(p.Grants))
	for _, g := range p.Grants {
		if strings.TrimSpace(g.Scope) == "" || g.Exp <= nowUnix {
			continue
		}
		active = append(active, g)
	}
	p.Grants = active
	return p, true
}

func (pm *PassManager) sign(payloadB64 string) string {
	mac := hmac.New(sha256.New, pm.key)
	mac.Write([]byte(payloadB64))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// MergeGrants merges incoming grants onto existing active grants, deduplicating by scope name
// (updating expiry/version) and preserving FIFO ordering capped at maxPassGrants.
func MergeGrants(existing, incoming []PassGrant, now time.Time) []PassGrant {
	nowUnix := now.Unix()
	index := make(map[string]int, len(existing)+len(incoming))
	out := make([]PassGrant, 0, len(existing)+len(incoming))

	add := func(g PassGrant) {
		g.Scope = strings.TrimSpace(g.Scope)
		if g.Scope == "" || g.Exp <= nowUnix {
			return
		}
		if idx, exists := index[g.Scope]; exists {
			out[idx] = g
			return
		}
		index[g.Scope] = len(out)
		out = append(out, g)
	}

	for _, g := range existing {
		add(g)
	}
	for _, g := range incoming {
		add(g)
	}
	if len(out) > maxPassGrants {
		out = out[len(out)-maxPassGrants:]
	}
	return out
}

// ReadFromRequest decodes td_reader_pass from the incoming HTTP request.
func (pm *PassManager) ReadFromRequest(r *http.Request) (PassPayload, bool) {
	if pm == nil || r == nil {
		return PassPayload{}, false
	}
	c, err := r.Cookie(PassCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return PassPayload{}, false
	}
	return pm.Decode(c.Value, time.Now())
}

// ReadLatest reads the most recent td_reader_pass written earlier in the same HTTP response
// (so multiple grants in one request accumulate cleanly), falling back to the incoming request cookie.
func (pm *PassManager) ReadLatest(w http.ResponseWriter, r *http.Request) (PassPayload, bool) {
	if pm == nil {
		return PassPayload{}, false
	}
	if w != nil {
		cookies := w.Header().Values("Set-Cookie")
		prefix := PassCookieName + "="
		for i := len(cookies) - 1; i >= 0; i-- {
			raw := strings.TrimSpace(cookies[i])
			if !strings.HasPrefix(raw, prefix) {
				continue
			}
			val := raw[len(prefix):]
			if semi := strings.IndexByte(val, ';'); semi >= 0 {
				val = val[:semi]
			}
			val = strings.TrimSpace(val)
			if val == "" {
				return PassPayload{}, false
			}
			return pm.Decode(val, time.Now())
		}
	}
	return pm.ReadFromRequest(r)
}

func stripResponseCookies(w http.ResponseWriter, names ...string) {
	if w == nil || len(names) == 0 {
		return
	}
	existing := w.Header()["Set-Cookie"]
	if len(existing) == 0 {
		return
	}
	kept := existing[:0]
	for _, raw := range existing {
		trimmed := strings.TrimSpace(raw)
		drop := false
		for _, name := range names {
			if strings.HasPrefix(trimmed, name+"=") {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, raw)
		}
	}
	if len(kept) == 0 {
		w.Header().Del("Set-Cookie")
	} else {
		w.Header()["Set-Cookie"] = kept
	}
}

// WritePassCookies writes both the HttpOnly td_reader_pass and the non-HttpOnly td_reader_hint=1 cookie.
func (pm *PassManager) WritePassCookies(w http.ResponseWriter, r *http.Request, payload PassPayload) {
	if pm == nil || w == nil {
		return
	}
	if len(payload.Grants) == 0 && payload.MemberID == "" {
		pm.ClearPassCookies(w, r)
		return
	}
	val := pm.Encode(payload)
	if val == "" {
		return
	}
	maxExp := int64(0)
	for _, g := range payload.Grants {
		if g.Exp > maxExp {
			maxExp = g.Exp
		}
	}
	maxAge := int(time.Until(time.Unix(maxExp, 0)).Seconds())
	if maxAge < 60 {
		maxAge = 3600
	}
	cookiePath := "/"
	if r != nil {
		if bp := core.BasePath(r.Context()); bp != "" {
			cookiePath = bp
		}
	}
	secure := r != nil && core.IsHTTPS(r)

	stripResponseCookies(w, PassCookieName, HintCookieName)
	http.SetCookie(w, &http.Cookie{
		Name:     PassCookieName,
		Value:    val,
		Path:     cookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     HintCookieName,
		Value:    "1",
		Path:     cookiePath,
		MaxAge:   maxAge,
		HttpOnly: false,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearPassCookies expires both td_reader_pass and td_reader_hint cookies.
func (pm *PassManager) ClearPassCookies(w http.ResponseWriter, r *http.Request) {
	if w == nil {
		return
	}
	cookiePath := "/"
	if r != nil {
		if bp := core.BasePath(r.Context()); bp != "" {
			cookiePath = bp
		}
	}
	secure := r != nil && core.IsHTTPS(r)
	stripResponseCookies(w, PassCookieName, HintCookieName)
	for _, name := range []string{PassCookieName, HintCookieName} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     cookiePath,
			MaxAge:   -1,
			HttpOnly: name == PassCookieName,
			Secure:   secure,
			SameSite: http.SameSiteLaxMode,
		})
	}
}
