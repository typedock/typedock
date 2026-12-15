package reader

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"golang.org/x/crypto/bcrypt"
)

// Context is the normalized reader entitlement context for the current request.
type Context struct {
	Authenticated bool           `json:"authenticated"`
	MemberID      string         `json:"member_id,omitempty"`
	Nickname      string         `json:"nickname,omitempty"`
	Scopes        []string       `json:"scopes"`
	Attributes    map[string]any `json:"attributes,omitempty"`

	// Internal tracking for passcode version verification (not serialized to JSON).
	passGrants     []PassGrant
	externalScopes []string
}

// ResolverInput is passed to plugin-registered reader resolvers.
type ResolverInput struct {
	Path    string
	Query   map[string]string
	Headers map[string]string
	Cookies map[string]string
	IP      string
}

// ResolverResult is returned by a plugin-registered reader resolver.
type ResolverResult struct {
	Authenticated bool
	MemberID      string
	Nickname      string
	Scopes        []string
	Attributes    map[string]any
	GrantScopes   []string // Optional scopes to persist into td_reader_pass cookie
	GrantTTLSec   int
	RedirectURL   string // Optional clean relative redirect path after cookie promotion
	UnlockMethod  string
}

// ResolverFunc inspects an incoming HTTP request and optionally yields reader entitlements.
type ResolverFunc func(ctx context.Context, in ResolverInput) (*ResolverResult, error)

type registeredResolver struct {
	pluginSlug    string
	allowedScopes []string
	fn            ResolverFunc
}

// GrantMeta carries optional identity/analytics metadata when persisting a local reader pass.
type GrantMeta struct {
	MemberID     string
	Nickname     string
	Attributes   map[string]any
	PostID       string
	UnlockMethod string
}

// GateDecision summarizes the evaluation of a reader_gate component for a request.
type GateDecision struct {
	Authorized          bool
	RequiredPatterns    []string
	HasPostPasscode     bool
	MatchedPasscodeType bool
}

// Service coordinates reader scopes, pass cookies, JWT/JWKS verification, plugin resolvers,
// gate evaluation, public reader endpoints, and CAPI/analytics events.
type Service struct {
	Scopes           *ScopeService
	Passes           *PassManager
	JWKS             *JWKSFetcher
	Posts            *content.PostService
	ChallengeLimiter *core.RateLimiter
	Logger           *slog.Logger

	// Optional hooks wired by main.go / plugin.Manager
	EmitEvent         func(ctx context.Context, event string, payload map[string]any)
	VerifyCaptcha     func(r *http.Request) (bool, error)
	RenderCaptchaHTML func() string
	RenderFormBlock   func(formSlug string) (string, error)
	SiteLanguage      func() string

	mu        sync.RWMutex
	resolvers []registeredResolver
}

// NewService creates a Reader Service with a strict fail-close IP challenge limiter.
func NewService(scopes *ScopeService, passes *PassManager, posts *content.PostService, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		Scopes:           scopes,
		Passes:           passes,
		JWKS:             NewJWKSFetcher(nil),
		Posts:            posts,
		ChallengeLimiter: core.NewStrictRateLimiter(20, time.Minute, 10000),
		Logger:           logger,
	}
}

// RegisterResolver attaches a plugin's reader resolver bounded by its manifest allowedScopes.
func (s *Service) RegisterResolver(pluginSlug string, allowedScopes []string, fn ResolverFunc) {
	if s == nil || fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]string, len(allowedScopes))
	copy(copied, allowedScopes)
	s.resolvers = append(s.resolvers, registeredResolver{
		pluginSlug:    pluginSlug,
		allowedScopes: copied,
		fn:            fn,
	})
}

// UnregisterResolversForPlugin removes all reader resolvers registered by pluginSlug.
func (s *Service) UnregisterResolversForPlugin(pluginSlug string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.resolvers[:0]
	for _, r := range s.resolvers {
		if r.pluginSlug != pluginSlug {
			kept = append(kept, r)
		}
	}
	s.resolvers = kept
}

// Register mounts public reader endpoints on mux.
func (s *Service) Register(mux *http.ServeMux) {
	if s == nil || mux == nil {
		return
	}
	mux.HandleFunc("GET /api/reader/me", s.handleMe)
	mux.HandleFunc("POST /_reader/unlock", s.handleUnlock)
	mux.HandleFunc("POST /_reader/logout", s.handleLogout)
}

// Resolve evaluates the current request's reader pass cookie and all registered plugin resolvers.
// If a resolver grants scopes and requests a clean redirect (e.g. stripping ?access_token=),
// Resolve writes the cookie + 302 redirect and returns redirected=true.
func (s *Service) Resolve(w http.ResponseWriter, r *http.Request) (*Context, bool) {
	rc := &Context{Scopes: []string{}}
	if s == nil || r == nil {
		return rc, false
	}

	now := time.Now()
	var currentPass PassPayload
	if s.Passes != nil {
		if p, ok := s.Passes.ReadLatest(w, r); ok {
			currentPass = p
			rc.passGrants = append(rc.passGrants, p.Grants...)
			if p.MemberID != "" {
				rc.MemberID = p.MemberID
			}
			if p.Nickname != "" {
				rc.Nickname = p.Nickname
			}
			if len(p.Attributes) > 0 {
				rc.Attributes = cloneMap(p.Attributes)
			}
		}
	}

	// Build safe snapshot of active passcode scope versions from DB so invalidated passcode grants
	// are excluded from rc.Scopes (including /api/reader/me).
	scopeMap := s.loadScopeMap()
	validPassScopes := make([]string, 0, len(rc.passGrants))
	for _, g := range rc.passGrants {
		if g.Exp <= now.Unix() {
			continue
		}
		norm := NormalizeScope(g.Scope)
		if sc, ok := scopeMap[norm]; ok && sc.UnlockType == UnlockTypePasscode {
			if sc.PasscodeVer == "" || g.Ver != sc.PasscodeVer {
				continue
			}
		}
		validPassScopes = append(validPassScopes, norm)
	}

	// Run plugin resolvers
	s.mu.RLock()
	resolvers := make([]registeredResolver, len(s.resolvers))
	copy(resolvers, s.resolvers)
	s.mu.RUnlock()

	var pendingRedirect string
	if len(resolvers) > 0 {
		in := buildResolverInput(r)
		for _, rr := range resolvers {
			res, err := rr.fn(r.Context(), in)
			if err != nil {
				s.Logger.Warn("reader resolver error", "plugin", rr.pluginSlug, "err", err)
				continue
			}
			if res == nil {
				continue
			}
			allowedScopes, dropped := FilterAllowedScopes(res.Scopes, rr.allowedScopes)
			if len(dropped) > 0 {
				s.Logger.Warn("reader resolver emitted disallowed scopes (dropped)", "plugin", rr.pluginSlug, "dropped", dropped)
			}
			allowedGrants, droppedGrants := FilterAllowedScopes(res.GrantScopes, rr.allowedScopes)
			if len(droppedGrants) > 0 {
				s.Logger.Warn("reader resolver attempted to grant disallowed scopes (dropped)", "plugin", rr.pluginSlug, "dropped", droppedGrants)
			}

			if res.Authenticated || len(allowedScopes) > 0 || len(allowedGrants) > 0 {
				rc.Authenticated = true
			}
			if res.MemberID != "" {
				rc.MemberID = strings.TrimSpace(res.MemberID)
			}
			if res.Nickname != "" {
				rc.Nickname = strings.TrimSpace(res.Nickname)
			}
			if attrs := SanitizeAttributes(res.Attributes); len(attrs) > 0 {
				if rc.Attributes == nil {
					rc.Attributes = make(map[string]any, len(attrs))
				}
				for k, v := range attrs {
					rc.Attributes[k] = v
				}
			}
			rc.externalScopes = appendUniqueStrings(rc.externalScopes, allowedScopes...)

			if len(allowedGrants) > 0 && w != nil && s.Passes != nil {
				ttl := res.GrantTTLSec
				if ttl <= 0 {
					ttl = DefaultScopeTTLSeconds
				}
				exp := now.Add(time.Duration(ttl) * time.Second).Unix()
				incoming := make([]PassGrant, 0, len(allowedGrants))
				for _, sc := range allowedGrants {
					incoming = append(incoming, PassGrant{Scope: sc, Exp: exp})
				}
				currentPass.Grants = MergeGrants(currentPass.Grants, incoming, now)
				if rc.MemberID != "" {
					currentPass.MemberID = rc.MemberID
				}
				if rc.Nickname != "" {
					currentPass.Nickname = rc.Nickname
				}
				if len(rc.Attributes) > 0 {
					currentPass.Attributes = cloneMap(rc.Attributes)
				}
				s.Passes.WritePassCookies(w, r, currentPass)
				rc.passGrants = currentPass.Grants
				validPassScopes = appendUniqueStrings(validPassScopes, allowedGrants...)

				method := strings.TrimSpace(res.UnlockMethod)
				if method == "" {
					method = "plugin:" + rr.pluginSlug
				}
				rc.Scopes = appendUniqueStrings(validPassScopes, rc.externalScopes...)
				s.EmitUnlocked(r, "", method, rc, allowedGrants)
			}

			if res.RedirectURL != "" && pendingRedirect == "" {
				if safe := sanitizeLocalRedirect(res.RedirectURL); safe != "" {
					if bp := core.BasePath(r.Context()); bp != "" && safe != bp && !strings.HasPrefix(safe, bp+"/") {
						safe = core.URL(r.Context(), safe)
					}
					pendingRedirect = safe
				}
			}
		}
	}

	rc.Scopes = appendUniqueStrings(validPassScopes, rc.externalScopes...)
	if len(rc.Scopes) > 0 || rc.MemberID != "" {
		rc.Authenticated = true
	}

	if pendingRedirect != "" && w != nil {
		w.Header().Set("Cache-Control", "private, no-store")
		http.Redirect(w, r, pendingRedirect, http.StatusFound)
		return rc, true
	}
	return rc, false
}

// GrantForPlugin is the Go core gatekeeper for plugin ctx.reader.grant(...).
func (s *Service) GrantForPlugin(
	w http.ResponseWriter,
	r *http.Request,
	pluginSlug string,
	allowedPatterns []string,
	candidateScopes []string,
	ttlSeconds int,
	meta GrantMeta,
) ([]string, []string) {
	return s.GrantForPluginContext(requestOrBgContext(r), w, r, pluginSlug, allowedPatterns, candidateScopes, ttlSeconds, meta)
}

// GrantForPluginContext enforces manifest allowedScopes, accumulates merged grants into td_reader_pass,
// and emits reader.unlocked while preserving the active plugin execution context.
func (s *Service) GrantForPluginContext(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	pluginSlug string,
	allowedPatterns []string,
	candidateScopes []string,
	ttlSeconds int,
	meta GrantMeta,
) ([]string, []string) {
	allowed, dropped := FilterAllowedScopes(candidateScopes, allowedPatterns)
	if len(dropped) > 0 && s != nil && s.Logger != nil {
		s.Logger.Warn("plugin attempted to grant disallowed scopes (dropped)", "plugin", pluginSlug, "dropped", dropped)
	}
	if s == nil || s.Passes == nil || w == nil || len(allowed) == 0 {
		return allowed, dropped
	}
	if ttlSeconds <= 0 {
		ttlSeconds = DefaultScopeTTLSeconds
	}
	now := time.Now()
	exp := now.Add(time.Duration(ttlSeconds) * time.Second).Unix()
	current, _ := s.Passes.ReadLatest(w, r)
	incoming := make([]PassGrant, 0, len(allowed))
	for _, sc := range allowed {
		incoming = append(incoming, PassGrant{Scope: sc, Exp: exp})
	}
	current.Grants = MergeGrants(current.Grants, incoming, now)
	if strings.TrimSpace(meta.MemberID) != "" {
		current.MemberID = strings.TrimSpace(meta.MemberID)
	}
	if strings.TrimSpace(meta.Nickname) != "" {
		current.Nickname = strings.TrimSpace(meta.Nickname)
	}
	if attrs := SanitizeAttributes(meta.Attributes); len(attrs) > 0 {
		if current.Attributes == nil {
			current.Attributes = make(map[string]any, len(attrs))
		}
		for k, v := range attrs {
			current.Attributes[k] = v
		}
	}
	s.Passes.WritePassCookies(w, r, current)

	rc := &Context{
		Authenticated: true,
		MemberID:      current.MemberID,
		Nickname:      current.Nickname,
		Scopes:        allowed,
		Attributes:    current.Attributes,
	}
	method := strings.TrimSpace(meta.UnlockMethod)
	if method == "" {
		method = "plugin:" + pluginSlug
	}
	s.EmitUnlockedContext(ctx, r, meta.PostID, method, rc, allowed)
	return allowed, dropped
}

// HandleFormSubmitted grants any reader_scopes linked to formSlug via unlock_type="form".
func (s *Service) HandleFormSubmitted(w http.ResponseWriter, r *http.Request, formSlug, submissionID string) []string {
	return s.HandleFormSubmittedContext(requestOrBgContext(r), w, r, formSlug, submissionID)
}

// HandleFormSubmittedContext grants form-linked reader_scopes while preserving the caller execution context.
func (s *Service) HandleFormSubmittedContext(ctx context.Context, w http.ResponseWriter, r *http.Request, formSlug, submissionID string) []string {
	if s == nil || s.Scopes == nil || s.Passes == nil || w == nil {
		return nil
	}
	linked, err := s.Scopes.FindByFormSlug(formSlug)
	if err != nil || len(linked) == 0 {
		return nil
	}
	now := time.Now()
	current, _ := s.Passes.ReadLatest(w, r)
	incoming := make([]PassGrant, 0, len(linked))
	granted := make([]string, 0, len(linked))
	for _, sc := range linked {
		ttl := sc.TTLSeconds
		if ttl <= 0 {
			ttl = DefaultScopeTTLSeconds
		}
		incoming = append(incoming, PassGrant{
			Scope: sc.Scope,
			Exp:   now.Add(time.Duration(ttl) * time.Second).Unix(),
		})
		granted = append(granted, sc.Scope)
	}
	current.Grants = MergeGrants(current.Grants, incoming, now)
	if current.MemberID == "" && strings.TrimSpace(submissionID) != "" {
		current.MemberID = "lead_" + strings.TrimSpace(submissionID)
	}
	s.Passes.WritePassCookies(w, r, current)

	rc := &Context{
		Authenticated: true,
		MemberID:      current.MemberID,
		Scopes:        granted,
		Attributes:    map[string]any{"form_slug": formSlug},
	}
	s.EmitUnlockedContext(ctx, r, "", "form:"+formSlug, rc, granted)
	return granted
}

// EvaluateGate checks whether readerCtx satisfies the reader_gate params on post.
func (s *Service) EvaluateGate(post *content.Post, gateParams map[string]any, rc *Context) GateDecision {
	reqPatterns := ExtractRequiredPatterns(gateParams)
	postHash := strings.TrimSpace(paramStr(gateParams, "passcode_hash"))
	postVer := strings.TrimSpace(paramStr(gateParams, "passcode_ver"))
	hasPostPasscode := postHash != ""

	dec := GateDecision{
		RequiredPatterns: reqPatterns,
		HasPostPasscode:  hasPostPasscode,
	}
	if rc == nil {
		return dec
	}

	// 1. Check per-post passcode grant ("post:<postID>" matching current passcode_ver)
	if hasPostPasscode && post != nil && post.ID != "" {
		wantScope := ReservedPostScopePrefix + post.ID
		nowUnix := time.Now().Unix()
		for _, g := range rc.passGrants {
			if g.Exp <= nowUnix {
				continue
			}
			if g.Scope == wantScope && (postVer == "" || g.Ver == postVer) {
				dec.Authorized = true
				dec.MatchedPasscodeType = true
				return dec
			}
		}
	}

	// 2. Check scope patterns against effective scopes (already version-checked for passcode scopes)
	if len(reqPatterns) > 0 {
		// Filter out post:* grants when matching normal scope patterns
		nonPostScopes := make([]string, 0, len(rc.Scopes))
		for _, sc := range rc.Scopes {
			if !strings.HasPrefix(sc, ReservedPostScopePrefix) {
				nonPostScopes = append(nonPostScopes, sc)
			}
		}
		if MatchAnyScope(nonPostScopes, reqPatterns) {
			dec.Authorized = true
			return dec
		}
	}
	return dec
}

// RenderGateHTML builds the locked-state gate card HTML by composing selected scope actions
// and automatic default copy (overridable via gateParams["heading"] / gateParams["description"]).
type gateCopy struct {
	passcodeCondition   string
	joinOr              string
	defaultHeading      string
	headingFmt          string
	errInvalid          string
	errRateLimited      string
	errCaptcha          string
	passcodePlaceholder string
	passcodeAriaLabel   string
	submitLabel         string
	formCTAFmt          string
	externalCTAFmt      string
}

func gateCopyForLanguage(lang string) gateCopy {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(lang)), "ja") {
		return gateCopy{
			passcodeCondition:   "パスワードを知っている方",
			joinOr:              "、または",
			defaultHeading:      "この記事の続きは限定公開です",
			headingFmt:          "この記事の続きは、%s限定です",
			errInvalid:          "合言葉が一致しませんでした。もう一度お試しください。",
			errRateLimited:      "試行回数が多すぎます。しばらく時間をおいてから再度お試しください。",
			errCaptcha:          "認証チェックに失敗しました。もう一度お試しください。",
			passcodePlaceholder: "パスワード / 合言葉を入力",
			passcodeAriaLabel:   "パスワード / 合言葉",
			submitLabel:         "続きを読む",
			formCTAFmt:          "%sとして登録して読む",
			externalCTAFmt:      "%sでログイン",
		}
	}
	return gateCopy{
		passcodeCondition:   "readers with the passcode",
		joinOr:              " or ",
		defaultHeading:      "This content is restricted",
		headingFmt:          "Continue reading — available to %s",
		errInvalid:          "Invalid passcode. Please try again.",
		errRateLimited:      "Too many attempts. Please wait a moment and try again.",
		errCaptcha:          "Verification failed. Please try again.",
		passcodePlaceholder: "Enter passcode",
		passcodeAriaLabel:   "Passcode",
		submitLabel:         "Unlock & Continue",
		formCTAFmt:          "Sign up as %s to read",
		externalCTAFmt:      "Sign in with %s",
	}
}

func (s *Service) RenderGateHTML(r *http.Request, post *content.Post, gateParams map[string]any) string {
	lang := "en"
	if s != nil && s.SiteLanguage != nil {
		if l := strings.TrimSpace(s.SiteLanguage()); l != "" {
			lang = l
		}
	}
	copySet := gateCopyForLanguage(lang)

	reqPatterns := ExtractRequiredPatterns(gateParams)
	hasPostPasscode := strings.TrimSpace(paramStr(gateParams, "passcode_hash")) != ""

	scopeMap := s.loadScopeMap()
	var matchedScopes []*Scope
	var conditionLabels []string
	needsPasscodeForm := hasPostPasscode
	if hasPostPasscode {
		conditionLabels = append(conditionLabels, copySet.passcodeCondition)
	}

	seenScope := map[string]bool{}
	for _, pat := range reqPatterns {
		if sc, ok := scopeMap[pat]; ok {
			if !seenScope[sc.Scope] {
				seenScope[sc.Scope] = true
				matchedScopes = append(matchedScopes, sc)
				conditionLabels = append(conditionLabels, sc.Name)
				if sc.UnlockType == UnlockTypePasscode {
					needsPasscodeForm = true
				}
			}
			continue
		}
		// Wildcard pattern (e.g. "plan:*"): collect matching registered scopes for labels & CTAs
		if strings.HasSuffix(pat, "*") {
			foundAny := false
			for _, sc := range scopeMap {
				if scopeMatchesPatterns(sc.Scope, []string{pat}) && !seenScope[sc.Scope] {
					seenScope[sc.Scope] = true
					matchedScopes = append(matchedScopes, sc)
					conditionLabels = append(conditionLabels, sc.Name)
					if sc.UnlockType == UnlockTypePasscode {
						needsPasscodeForm = true
					}
					foundAny = true
				}
			}
			if !foundAny {
				conditionLabels = append(conditionLabels, pat)
			}
		} else {
			conditionLabels = append(conditionLabels, pat)
		}
	}

	heading := strings.TrimSpace(paramStr(gateParams, "heading"))
	if heading == "" {
		if len(conditionLabels) == 0 {
			heading = copySet.defaultHeading
		} else {
			heading = fmt.Sprintf(copySet.headingFmt, strings.Join(conditionLabels, copySet.joinOr))
		}
	}
	description := strings.TrimSpace(paramStr(gateParams, "description"))

	returnTo := "/"
	var gateErr string
	if r != nil && r.URL != nil {
		cleanQ := r.URL.Query()
		gateErr = strings.TrimSpace(cleanQ.Get("gate_error"))
		cleanQ.Del("gate_error")
		returnTo = core.URL(r.Context(), r.URL.Path)
		if enc := cleanQ.Encode(); enc != "" {
			returnTo += "?" + enc
		}
	}
	postID := ""
	if post != nil {
		postID = post.ID
	}
	unlockAction := "/_reader/unlock"
	if r != nil {
		unlockAction = core.URL(r.Context(), "/_reader/unlock")
	}

	var b strings.Builder
	b.WriteString(`<section class="td-reader-gate" style="margin:2rem 0;padding:1.75rem;border:1px solid #cbd5e1;border-radius:12px;background:#f8fafc">`)
	b.WriteString(`<h3 class="td-reader-gate-heading" style="margin:0 0 0.5rem;font-size:1.15rem;font-weight:700;color:#0f172a">`)
	b.WriteString(html.EscapeString(heading))
	b.WriteString(`</h3>`)

	if description != "" {
		b.WriteString(`<p class="td-reader-gate-desc" style="margin:0 0 1rem;color:#475569;font-size:0.95rem">`)
		b.WriteString(html.EscapeString(description))
		b.WriteString(`</p>`)
	}

	if gateErr != "" {
		errMsg := copySet.errInvalid
		if gateErr == "rate_limited" {
			errMsg = copySet.errRateLimited
		} else if gateErr == "captcha" {
			errMsg = copySet.errCaptcha
		}
		b.WriteString(`<p class="td-reader-gate-error" role="alert" style="margin:0 0 1rem;padding:0.65rem 0.9rem;border-radius:8px;background:#fef2f2;color:#b91c1c;font-size:0.9rem">`)
		b.WriteString(html.EscapeString(errMsg))
		b.WriteString(`</p>`)
	}

	if needsPasscodeForm {
		b.WriteString(`<form method="post" action="` + html.EscapeString(unlockAction) + `" class="td-reader-gate-form" style="display:flex;flex-wrap:wrap;gap:0.5rem;align-items:center;margin:0 0 1rem">`)
		b.WriteString(`<input type="hidden" name="post_id" value="` + html.EscapeString(postID) + `">`)
		b.WriteString(`<input type="hidden" name="return_to" value="` + html.EscapeString(returnTo) + `">`)
		b.WriteString(`<input type="password" name="passcode" required autocomplete="off" placeholder="` + html.EscapeString(copySet.passcodePlaceholder) + `" aria-label="` + html.EscapeString(copySet.passcodeAriaLabel) + `" style="flex:1;min-width:200px;padding:0.6rem 0.85rem;border:1px solid #cbd5e1;border-radius:8px;background:#fff;font-size:0.95rem">`)
		b.WriteString(`<button type="submit" style="padding:0.6rem 1.2rem;border:none;border-radius:8px;background:#0f172a;color:#fff;font-weight:600;cursor:pointer">` + html.EscapeString(copySet.submitLabel) + `</button>`)
		if s.RenderCaptchaHTML != nil {
			if capHTML := strings.TrimSpace(s.RenderCaptchaHTML()); capHTML != "" {
				b.WriteString(`<div style="flex-basis:100%;margin-top:0.4rem">` + capHTML + `</div>`)
			}
		}
		b.WriteString(`</form>`)
	}

	// Render action CTAs / embedded forms for linked form/external scopes
	var buttons []string
	var embeddedForms []string
	absReturnTo := returnTo
	if r != nil {
		absReturnTo = core.RequestOrigin(r) + returnTo
	}
	for _, sc := range matchedScopes {
		switch sc.UnlockType {
		case UnlockTypeForm:
			if sc.CTAURL != "" {
				href := expandReturnTo(sc.CTAURL, absReturnTo)
				label := sc.CTALabel
				if label == "" {
					label = fmt.Sprintf(copySet.formCTAFmt, sc.Name)
				}
				buttons = append(buttons, renderCTALink(href, label))
			} else if sc.FormSlug != "" && s.RenderFormBlock != nil {
				if formHTML, err := s.RenderFormBlock(sc.FormSlug); err == nil && strings.TrimSpace(formHTML) != "" {
					embeddedForms = append(embeddedForms, formHTML)
				}
			}
		case UnlockTypeExternal:
			if sc.CTAURL != "" {
				href := expandReturnTo(sc.CTAURL, absReturnTo)
				label := sc.CTALabel
				if label == "" {
					label = fmt.Sprintf(copySet.externalCTAFmt, sc.Name)
				}
				buttons = append(buttons, renderCTALink(href, label))
			}
		}
	}

	if len(buttons) > 0 {
		b.WriteString(`<div class="td-reader-gate-actions" style="display:flex;flex-wrap:wrap;gap:0.6rem;margin-top:0.75rem">`)
		for _, btn := range buttons {
			b.WriteString(btn)
		}
		b.WriteString(`</div>`)
	}
	for _, fh := range embeddedForms {
		b.WriteString(`<div class="td-reader-gate-embedded-form" style="margin-top:1rem">`)
		b.WriteString(fh)
		b.WriteString(`</div>`)
	}
	if len(embeddedForms) > 0 {
		b.WriteString(`<script>(function(){if(window.__tdReaderGateReloadBound)return;window.__tdReaderGateReloadBound=true;document.addEventListener("td:form:submitted",function(e){if(!e||!e.target||!e.target.closest)return;if(e.target.closest(".td-reader-gate-embedded-form")){if(e.detail&&e.detail.redirect_url)return;window.location.reload();}});})();</script>`)
	}

	b.WriteString(`</section>`)
	return b.String()
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")
	rc, redirected := s.Resolve(w, r)
	if redirected {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(rc); err != nil {
		s.Logger.Debug("write /api/reader/me response failed", "err", err)
	}
}

func (s *Service) handleUnlock(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission", http.StatusBadRequest)
		return
	}
	returnTo := sanitizeLocalRedirect(r.FormValue("return_to"))
	if returnTo == "" {
		returnTo = core.URL(r.Context(), "/")
	}

	// Common IP-keyed fail-close rate limiter across all reader unlock challenges
	ip := core.ClientIP(r)
	if s.ChallengeLimiter != nil && !s.ChallengeLimiter.Allow(ip) {
		http.Redirect(w, r, appendQueryParam(returnTo, "gate_error", "rate_limited"), http.StatusSeeOther)
		return
	}

	// Optional captcha provider integration (e.g. Cloudflare Turnstile)
	if s.VerifyCaptcha != nil {
		ok, err := s.VerifyCaptcha(r)
		if err != nil || !ok {
			http.Redirect(w, r, appendQueryParam(returnTo, "gate_error", "captcha"), http.StatusSeeOther)
			return
		}
	}

	passcode := strings.TrimSpace(r.FormValue("passcode"))
	postID := strings.TrimSpace(r.FormValue("post_id"))
	if passcode == "" || postID == "" || s.Posts == nil {
		http.Redirect(w, r, appendQueryParam(returnTo, "gate_error", "invalid"), http.StatusSeeOther)
		return
	}

	post, err := s.Posts.GetByID(postID)
	if err != nil || post == nil || !post.HasReaderGate {
		http.Redirect(w, r, appendQueryParam(returnTo, "gate_error", "invalid"), http.StatusSeeOther)
		return
	}
	gateParams, ok := content.ExtractReaderGateParams(post.Body)
	if !ok {
		http.Redirect(w, r, appendQueryParam(returnTo, "gate_error", "invalid"), http.StatusSeeOther)
		return
	}

	now := time.Now()
	var matchedGrant *PassGrant
	var unlockMethod string

	// 1. Try per-post passcode
	if postHash := strings.TrimSpace(paramStr(gateParams, "passcode_hash")); postHash != "" {
		if bcrypt.CompareHashAndPassword([]byte(postHash), []byte(passcode)) == nil {
			matchedGrant = &PassGrant{
				Scope: ReservedPostScopePrefix + post.ID,
				Exp:   now.Add(time.Duration(DefaultScopeTTLSeconds) * time.Second).Unix(),
				Ver:   strings.TrimSpace(paramStr(gateParams, "passcode_ver")),
			}
			unlockMethod = "post_passcode"
		}
	}

	// 2. Try matching registered passcode scopes referenced by this gate
	if matchedGrant == nil {
		reqPatterns := ExtractRequiredPatterns(gateParams)
		scopeMap := s.loadScopeMap()
		for _, sc := range scopeMap {
			if sc.UnlockType != UnlockTypePasscode || sc.PasscodeHash == "" {
				continue
			}
			if !scopeMatchesPatterns(sc.Scope, reqPatterns) {
				continue
			}
			if bcrypt.CompareHashAndPassword([]byte(sc.PasscodeHash), []byte(passcode)) == nil {
				ttl := sc.TTLSeconds
				if ttl <= 0 {
					ttl = DefaultScopeTTLSeconds
				}
				matchedGrant = &PassGrant{
					Scope: sc.Scope,
					Exp:   now.Add(time.Duration(ttl) * time.Second).Unix(),
					Ver:   sc.PasscodeVer,
				}
				unlockMethod = "scope_passcode"
				break
			}
		}
	}

	if matchedGrant == nil {
		http.Redirect(w, r, appendQueryParam(returnTo, "gate_error", "invalid"), http.StatusSeeOther)
		return
	}

	var current PassPayload
	if s.Passes != nil {
		current, _ = s.Passes.ReadLatest(w, r)
		current.Grants = MergeGrants(current.Grants, []PassGrant{*matchedGrant}, now)
		s.Passes.WritePassCookies(w, r, current)
	}

	rc := &Context{
		Authenticated: true,
		MemberID:      current.MemberID,
		Nickname:      current.Nickname,
		Scopes:        []string{matchedGrant.Scope},
		Attributes:    current.Attributes,
	}
	s.EmitUnlocked(r, post.ID, unlockMethod, rc, []string{matchedGrant.Scope})

	http.Redirect(w, r, returnTo, http.StatusSeeOther)
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if s.Passes != nil {
		s.Passes.ClearPassCookies(w, r)
	}
	returnTo := sanitizeLocalRedirect(r.FormValue("return_to"))
	if returnTo == "" {
		returnTo = core.URL(r.Context(), "/")
	}
	http.Redirect(w, r, returnTo, http.StatusSeeOther)
}

func requestOrBgContext(r *http.Request) context.Context {
	if r != nil && r.Context() != nil {
		return r.Context()
	}
	return context.Background()
}

// EmitUnlocked publishes the "reader.unlocked" cross-plugin event (for CAPI / server-side analytics).
func (s *Service) EmitUnlocked(r *http.Request, postID, method string, rc *Context, grantedScopes []string) {
	s.EmitUnlockedContext(requestOrBgContext(r), r, postID, method, rc, grantedScopes)
}

// EmitUnlockedContext publishes "reader.unlocked" while preserving the active execution context.
func (s *Service) EmitUnlockedContext(ctx context.Context, r *http.Request, postID, method string, rc *Context, grantedScopes []string) {
	if s == nil || s.EmitEvent == nil {
		return
	}
	if ctx == nil {
		ctx = requestOrBgContext(r)
	}
	payload := buildReaderEventPayload(r, postID, method, rc, grantedScopes)
	s.EmitEvent(ctx, "reader.unlocked", payload)
}

// EmitViewed publishes the "reader.viewed" cross-plugin event when an authorized reader views a gated post.
func (s *Service) EmitViewed(r *http.Request, post *content.Post, rc *Context) {
	if s == nil || s.EmitEvent == nil || post == nil {
		return
	}
	var scopes []string
	if rc != nil {
		scopes = rc.Scopes
	}
	payload := buildReaderEventPayload(r, post.ID, "view", rc, scopes)
	payload["post_slug"] = post.Slug
	payload["post_title"] = post.Title
	s.EmitEvent(requestOrBgContext(r), "reader.viewed", payload)
}

func buildReaderEventPayload(r *http.Request, postID, method string, rc *Context, scopes []string) map[string]any {
	readerMap := map[string]any{
		"member_id":  "",
		"scopes":     scopes,
		"attributes": map[string]any{},
	}
	if rc != nil {
		readerMap["member_id"] = rc.MemberID
		if len(rc.Attributes) > 0 {
			readerMap["attributes"] = cloneMap(rc.Attributes)
		}
	}
	reqMap := map[string]any{
		"url":        "",
		"referrer":   "",
		"user_agent": "",
		"client_ip":  "",
	}
	path := ""
	if r != nil {
		path = r.URL.Path
		reqMap["url"] = core.RequestOrigin(r) + r.URL.RequestURI()
		reqMap["referrer"] = r.Referer()
		reqMap["user_agent"] = r.UserAgent()
		reqMap["client_ip"] = core.ClientIP(r)
	}
	return map[string]any{
		"event_id":      "evt_" + core.NewID(),
		"post_id":       postID,
		"path":          path,
		"unlock_method": method,
		"reader":        readerMap,
		"request":       reqMap,
	}
}

// ExtractRequiredPatterns parses both "scopes" (array or CSV) and "scope_patterns" (CSV) from gate params.
func ExtractRequiredPatterns(params map[string]any) []string {
	if len(params) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			p := NormalizeScope(part)
			if p == "" || p == "*" || seen[p] {
				continue
			}
			if !validScopePatternRe.MatchString(p) {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}

	switch v := params["scopes"].(type) {
	case string:
		add(v)
	case []string:
		for _, item := range v {
			add(item)
		}
	case []any:
		for _, item := range v {
			if str, ok := item.(string); ok {
				add(str)
			}
		}
	}
	if extra := paramStr(params, "scope_patterns"); extra != "" {
		add(extra)
	}
	return out
}

func (s *Service) loadScopeMap() map[string]*Scope {
	out := map[string]*Scope{}
	if s == nil || s.Scopes == nil {
		return out
	}
	list, err := s.Scopes.List()
	if err != nil {
		return out
	}
	for _, sc := range list {
		out[sc.Scope] = sc
	}
	return out
}

func buildResolverInput(r *http.Request) ResolverInput {
	in := ResolverInput{
		Path:    r.URL.Path,
		Query:   map[string]string{},
		Headers: map[string]string{},
		Cookies: map[string]string{},
		IP:      core.ClientIP(r),
	}
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			in.Query[k] = vals[0]
		}
	}
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if lk == "cookie" {
			continue
		}
		if len(vals) > 0 {
			in.Headers[lk] = vals[0]
		}
	}
	for _, c := range r.Cookies() {
		// Never expose TypeDock admin session or internal reader pass cookies to plugins.
		if c.Name == PassCookieName || strings.HasPrefix(c.Name, "typedock_session") || strings.HasPrefix(c.Name, "td_session") {
			continue
		}
		in.Cookies[c.Name] = c.Value
	}
	return in
}

func sanitizeLocalRedirect(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\r\n") {
		return ""
	}
	return raw
}

func appendQueryParam(rawURL, key, val string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	q.Set(key, val)
	u.RawQuery = q.Encode()
	return u.String()
}

func expandReturnTo(tpl, absReturnTo string) string {
	enc := url.QueryEscape(absReturnTo)
	replaced := strings.ReplaceAll(tpl, "{{return_to}}", enc)
	replaced = strings.ReplaceAll(replaced, "{return_to}", enc)
	return core.SanitizeSafeURL(replaced, false)
}

func renderCTALink(href, label string) string {
	if href == "" {
		return ""
	}
	return fmt.Sprintf(
		`<a href="%s" class="td-reader-gate-cta" style="display:inline-block;padding:0.6rem 1.1rem;border-radius:8px;background:#2563eb;color:#fff;text-decoration:none;font-weight:600;font-size:0.95rem">%s</a>`,
		html.EscapeString(href),
		html.EscapeString(label),
	)
}

func paramStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func appendUniqueStrings(base []string, extra ...string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, s := range base {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range extra {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
