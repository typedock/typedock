package plugin

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/dop251/goja"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/reader"
)

type httpCarrierKey struct{}

type httpCarrier struct {
	w http.ResponseWriter
	r *http.Request
}

func withHTTPContext(ctx context.Context, w http.ResponseWriter, r *http.Request) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, httpCarrierKey{}, httpCarrier{w: w, r: r})
}

func httpFromContext(ctx context.Context) (http.ResponseWriter, *http.Request, bool) {
	if ctx == nil {
		return nil, nil, false
	}
	c, ok := ctx.Value(httpCarrierKey{}).(httpCarrier)
	if !ok || c.w == nil || c.r == nil {
		return nil, nil, false
	}
	return c.w, c.r, true
}

// BindReaderService wires reader.Service into the plugin manager for:
// - cross-plugin reader.unlocked / reader.viewed event emission
// - form.submitted -> automatic reader_scopes cookie grant
// - optional captcha capability verification on unlock challenges
// - goja ctx.crypto.verifyJWT / ctx.reader.grant / ctx.registerReaderResolver APIs
func (m *Manager) BindReaderService(rs *reader.Service) {
	if m == nil || rs == nil {
		return
	}
	m.Reader = rs
	rs.EmitEvent = func(ctx context.Context, event string, payload map[string]any) {
		m.emitEventContext(ctx, "", event, payload)
	}
	rs.VerifyCaptcha = func(r *http.Request) (bool, error) {
		if !m.HasCapability("captcha") {
			return true, nil
		}
		token := strings.TrimSpace(r.FormValue("cf-turnstile-response"))
		if token == "" {
			token = strings.TrimSpace(r.FormValue("captcha_token"))
		}
		res, err := m.callCapabilityContext(r.Context(), "", "captcha", map[string]any{
			"action": "verify",
			"token":  token,
			"ip":     core.ClientIP(r),
		})
		if err != nil {
			return false, err
		}
		if rm, ok := res.(map[string]any); ok {
			if okVal, exists := rm["ok"]; exists {
				b, _ := okVal.(bool)
				return b, nil
			}
			if validVal, exists := rm["valid"]; exists {
				b, _ := validVal.(bool)
				return b, nil
			}
		}
		return false, nil
	}
	rs.RenderCaptchaHTML = func() string {
		if !m.HasCapability("captcha") {
			return ""
		}
		res, err := m.callCapabilityContext(context.Background(), "", "captcha", map[string]any{
			"action": "widget",
		})
		if err != nil || res == nil {
			return ""
		}
		if s, ok := res.(string); ok {
			return s
		}
		if rm, ok := res.(map[string]any); ok {
			if h, ok := rm["html"].(string); ok {
				return h
			}
		}
		return ""
	}
	m.registerCoreReaderListeners()
}

// registerCoreReaderListeners subscribes the Go core reader service to "form.submitted"
// so form-linked reader_scopes automatically grant td_reader_pass cookies on submission.
func (m *Manager) registerCoreReaderListeners() {
	if m == nil || m.Reader == nil {
		return
	}
	m.registerEventListenerContext("_core_reader", "form.submitted", func(ctx context.Context, payload map[string]any) (any, error) {
		w, r, ok := httpFromContext(ctx)
		if !ok || m.Reader == nil {
			return nil, nil
		}
		formMap, _ := payload["form"].(map[string]any)
		formSlug, _ := formMap["slug"].(string)
		if strings.TrimSpace(formSlug) == "" {
			return nil, nil
		}
		subMap, _ := payload["submission"].(map[string]any)
		subID, _ := subMap["id"].(string)
		granted := m.Reader.HandleFormSubmittedContext(ctx, w, r, formSlug, subID)
		return map[string]any{"granted": granted}, nil
	})
}

func (rt *JSRuntime) registerReaderAPIs(obj *goja.Object, slug string) {
	setProp := func(name string, val any) {
		if err := obj.Set(name, val); err != nil && rt.logger != nil {
			rt.logger.Warn("failed to bind reader plugin ctx property", "plugin", slug, "prop", name, "err", err)
		}
	}
	// ctx.crypto.verifyJWT(token, opts)
	setProp("crypto", map[string]any{
		"verifyJWT": func(token string, opts map[string]any) map[string]any {
			verifyOpts := reader.VerifyJWTOptions{}
			if opts != nil {
				if v, ok := opts["secret"].(string); ok {
					verifyOpts.Secret = v
				}
				if v, ok := opts["public_key"].(string); ok {
					verifyOpts.PublicKeyPEM = v
				} else if v, ok := opts["public_key_pem"].(string); ok {
					verifyOpts.PublicKeyPEM = v
				}
				if v, ok := opts["jwks_url"].(string); ok {
					verifyOpts.JWKSURL = v
				}
				if v, ok := opts["issuer"].(string); ok {
					verifyOpts.Issuer = v
				}
				if v, ok := opts["audience"].(string); ok {
					verifyOpts.Audience = v
				}
				if v, ok := toInt(opts["clock_skew"]); ok {
					verifyOpts.ClockSkewSec = v
				}
				switch algs := opts["algorithms"].(type) {
				case []any:
					for _, item := range algs {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							verifyOpts.AllowedAlgorithms = append(verifyOpts.AllowedAlgorithms, strings.TrimSpace(s))
						}
					}
				case []string:
					verifyOpts.AllowedAlgorithms = append(verifyOpts.AllowedAlgorithms, algs...)
				case string:
					if strings.TrimSpace(algs) != "" {
						verifyOpts.AllowedAlgorithms = []string{strings.TrimSpace(algs)}
					}
				}
			}

			var jwks *reader.JWKSFetcher
			if rt.manager != nil && rt.manager.Reader != nil {
				jwks = rt.manager.Reader.JWKS
			}

			var verified *reader.VerifiedJWT
			var verifyErr error
			rt.pauseTimerDuring(func() {
				ioCtx, cancel, _, ok := rt.ioContext(defaultPluginHTTPTimeout)
				if !ok {
					verifyErr = fmt.Errorf("plugin execution interrupted")
					return
				}
				defer cancel()
				verified, verifyErr = reader.VerifyJWT(ioCtx, token, verifyOpts, jwks)
			})
			if verifyErr != nil {
				return map[string]any{
					"ok":    false,
					"error": verifyErr.Error(),
				}
			}
			return map[string]any{
				"ok":     true,
				"header": verified.Header,
				"claims": verified.Claims,
			}
		},
	})

	// ctx.reader.grant(scopes, ttlSeconds?, opts?)
	setProp("reader", map[string]any{
		"grant": func(call goja.FunctionCall) goja.Value {
			if rt.manager == nil || rt.manager.Reader == nil {
				return rt.vm.ToValue(map[string]any{"ok": false, "error": "reader service unavailable"})
			}
			if len(call.Arguments) < 1 {
				return rt.vm.ToValue(map[string]any{"ok": false, "error": "scopes argument is required"})
			}
			w, r, ok := httpFromContext(rt.activeCtx)
			if !ok {
				return rt.vm.ToValue(map[string]any{"ok": false, "error": "reader.grant can only be called inside a public HTTP request"})
			}
			scopes := extractStringSlice(call.Arguments[0].Export())
			ttlSec := reader.DefaultScopeTTLSeconds
			if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				if n, ok := toInt(call.Arguments[1].Export()); ok && n > 0 {
					ttlSec = n
				}
			}
			var meta reader.GrantMeta
			if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) && !goja.IsNull(call.Arguments[2]) {
				if m, ok := call.Arguments[2].Export().(map[string]any); ok {
					meta.MemberID, _ = m["member_id"].(string)
					meta.Nickname, _ = m["nickname"].(string)
					meta.PostID, _ = m["post_id"].(string)
					meta.UnlockMethod, _ = m["unlock_method"].(string)
					if attrs, ok := m["attributes"].(map[string]any); ok {
						meta.Attributes = attrs
					}
				}
			}

			var granted, dropped []string
			rt.pauseTimerDuring(func() {
				ioCtx, cancel, _, ok := rt.ioContext(0)
				if !ok {
					return
				}
				defer cancel()
				grantCtx := withActivePlugin(ioCtx, slug)
				granted, dropped = rt.manager.Reader.GrantForPluginContext(
					grantCtx, w, r, slug, rt.manifest.ReaderScopes, scopes, ttlSec, meta,
				)
			})
			return rt.vm.ToValue(map[string]any{
				"ok":      len(granted) > 0,
				"granted": granted,
				"dropped": dropped,
			})
		},
	})

	// ctx.registerReaderResolver(fn)
	setProp("registerReaderResolver", func(fn goja.Callable) {
		if rt.manager == nil || rt.manager.Reader == nil || fn == nil {
			return
		}
		rt.manager.mu.Lock()
		rt.manager.pluginReaderResolvers = append(rt.manager.pluginReaderResolvers, slug)
		rt.manager.mu.Unlock()

		rt.manager.Reader.RegisterResolver(slug, rt.manifest.ReaderScopes, func(reqCtx context.Context, in reader.ResolverInput) (*reader.ResolverResult, error) {
			var exported any
			err := rt.withBudgetsContext(reqCtx, rt.timeout, rt.maxWall, func() error {
				arg := map[string]any{
					"path":    in.Path,
					"query":   in.Query,
					"headers": in.Headers,
					"cookies": in.Cookies,
					"ip":      in.IP,
				}
				val, callErr := fn(goja.Undefined(), rt.vm.ToValue(arg))
				if callErr != nil {
					return callErr
				}
				if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
					exported = val.Export()
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			m, ok := exported.(map[string]any)
			if !ok || len(m) == 0 {
				return nil, nil
			}
			res := &reader.ResolverResult{}
			if b, ok := m["authenticated"].(bool); ok {
				res.Authenticated = b
			}
			if v, ok := m["member_id"].(string); ok {
				res.MemberID = v
			}
			if v, ok := m["nickname"].(string); ok {
				res.Nickname = v
			}
			if v, ok := m["redirect_url"].(string); ok {
				res.RedirectURL = v
			}
			if v, ok := m["unlock_method"].(string); ok {
				res.UnlockMethod = v
			}
			if v, ok := toInt(m["grant_ttl"]); ok && v > 0 {
				res.GrantTTLSec = v
			} else if v, ok := toInt(m["grant_ttl_seconds"]); ok && v > 0 {
				res.GrantTTLSec = v
			}
			res.Scopes = extractStringSlice(m["scopes"])
			res.GrantScopes = extractStringSlice(m["grant_scopes"])
			if attrs, ok := m["attributes"].(map[string]any); ok {
				res.Attributes = attrs
			}
			return res, nil
		})
	})
}

func extractStringSlice(raw any) []string {
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{strings.TrimSpace(v)}
		}
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}
