package plugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/mail"
)

const (
	DefaultJSTimeout     = 200 * time.Millisecond
	maxPluginJSONLDBytes = 64 * 1024
)

// allowedPluginSiteOptions enumerates non-sensitive public site options readable by JS plugins via ctx.getSiteOption.
var allowedPluginSiteOptions = map[string]bool{
	"site.name":                true,
	"site.description":         true,
	"site.language":            true,
	"site.timezone":            true,
	"site.date_format":         true,
	"site.posts_per_page":      true,
	"site.posts_archive_slug":  true,
	"site.posts_archive_label": true,
	"site.post_permalink_mode": true,
	"site.favicon_url":         true,
	"site.url":                 true,
}

func isPluginAllowedSiteOption(slug, key string) bool {
	if strings.HasPrefix(key, "plugin."+slug+".") {
		return true
	}
	return allowedPluginSiteOptions[key]
}

// RouteHandler handles a plugin-registered HTTP route.
type RouteHandler func(w http.ResponseWriter, r *http.Request)

// JSRuntime hosts a single goja drop-in plugin in an isolated, timeout-bounded sandbox.
type JSRuntime struct {
	manifest *Manifest
	manager  *Manager
	scopedDB *ScopedDB
	timeout  time.Duration
	logger   *slog.Logger

	mu            sync.Mutex
	vm            *goja.Runtime
	activeTimer   *time.Timer
	activeTimeout time.Duration
}

func newJSRuntime(m *Manifest, mgr *Manager, timeout time.Duration) *JSRuntime {
	if timeout <= 0 {
		timeout = DefaultJSTimeout
	}
	return &JSRuntime{
		manifest: m,
		manager:  mgr,
		scopedDB: NewScopedDB(mgr.DB, m.Slug),
		timeout:  timeout,
		logger:   mgr.Logger,
	}
}

func (rt *JSRuntime) withTimeout(fn func() error) (err error) {
	return rt.withCustomTimeout(rt.timeout, fn)
}

func (rt *JSRuntime) withCustomTimeout(dur time.Duration, fn func() error) (err error) {
	if dur <= 0 {
		dur = rt.timeout
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()

	rt.activeTimeout = dur
	rt.vm.ClearInterrupt()
	rt.activeTimer = time.AfterFunc(dur, func() {
		rt.vm.Interrupt(fmt.Sprintf("plugin execution timeout (%s)", dur))
	})
	defer func() {
		if rt.activeTimer != nil {
			rt.activeTimer.Stop()
			rt.activeTimer = nil
		}
		rt.activeTimeout = 0
		rt.vm.ClearInterrupt()
		if rec := recover(); rec != nil {
			err = fmt.Errorf("plugin %q panic: %v", rt.manifest.Slug, rec)
		}
	}()
	return fn()
}

// pauseTimer pauses the CPU timeout during bounded Go network I/O (ctx.http(), api.fetch()), then resumes it.
func (rt *JSRuntime) pauseTimerDuring(fn func()) {
	if rt.activeTimer != nil {
		rt.activeTimer.Stop()
	}
	dur := rt.activeTimeout
	if dur <= 0 {
		dur = rt.timeout
	}
	defer func() {
		rt.activeTimer = time.AfterFunc(dur, func() {
			rt.vm.Interrupt(fmt.Sprintf("plugin execution timeout (%s)", dur))
		})
	}()
	fn()
}

// Load reads and executes the plugin's JS entrypoint and calls `init(ctx)` / `boot(ctx)` if exported.
func (rt *JSRuntime) Load() error {
	entryPath := filepath.Join(rt.manifest.Dir, filepath.FromSlash(rt.manifest.Entry))
	src, err := os.ReadFile(entryPath)
	if err != nil {
		return fmt.Errorf("read plugin entry %s: %w", entryPath, err)
	}

	// Run declared SQL migrations (strictly enforced by ScopedDB!)
	for _, migFile := range rt.manifest.Migrations {
		migPath := filepath.Join(rt.manifest.Dir, filepath.FromSlash(migFile))
		rawSQL, err := os.ReadFile(migPath)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", migFile, err)
		}
		for _, stmt := range strings.Split(string(rawSQL), ";") {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			if _, err := rt.scopedDB.Exec(stmt); err != nil {
				return fmt.Errorf("migration %s failed: %w", migFile, err)
			}
		}
	}

	rt.vm = goja.New()
	rt.vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
	_ = rt.vm.Set("btoa", func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	})
	_ = rt.vm.Set("atob", func(s string) string {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		if err != nil {
			panic(rt.vm.NewGoError(err))
		}
		return string(b)
	})

	ctxObj := rt.buildContextObject()
	_ = rt.vm.Set("ctx", ctxObj)
	_ = rt.vm.Set("module", map[string]any{"exports": map[string]any{}})
	_ = rt.vm.Set("console", map[string]any{
		"log": func(args ...any) {
			if rt.logger != nil {
				rt.logger.Info("plugin log", "plugin", rt.manifest.Slug, "msg", fmt.Sprint(args...))
			}
		},
		"warn": func(args ...any) {
			if rt.logger != nil {
				rt.logger.Warn("plugin warn", "plugin", rt.manifest.Slug, "msg", fmt.Sprint(args...))
			}
		},
		"error": func(args ...any) {
			if rt.logger != nil {
				rt.logger.Error("plugin error", "plugin", rt.manifest.Slug, "msg", fmt.Sprint(args...))
			}
		},
	})

	return rt.withTimeout(func() error {
		if _, err := rt.vm.RunString(string(src)); err != nil {
			return fmt.Errorf("eval %s: %w", rt.manifest.Entry, err)
		}
		// Support `function boot(ctx)` or `function init(ctx)` or `module.exports = function(ctx)`
		if fn, ok := goja.AssertFunction(rt.vm.Get("boot")); ok {
			if _, err := fn(goja.Undefined(), ctxObj); err != nil {
				return fmt.Errorf("boot(): %w", err)
			}
			return nil
		}
		if fn, ok := goja.AssertFunction(rt.vm.Get("init")); ok {
			if _, err := fn(goja.Undefined(), ctxObj); err != nil {
				return fmt.Errorf("init(): %w", err)
			}
			return nil
		}
		if modObj := rt.vm.Get("module"); modObj != nil {
			if exp := modObj.ToObject(rt.vm).Get("exports"); exp != nil {
				if fn, ok := goja.AssertFunction(exp); ok {
					if _, err := fn(goja.Undefined(), ctxObj); err != nil {
						return fmt.Errorf("module.exports(): %w", err)
					}
				}
			}
		}
		return nil
	})
}

func (rt *JSRuntime) buildContextObject() *goja.Object {
	obj := rt.vm.NewObject()
	slug := rt.manifest.Slug

	_ = obj.Set("slug", slug)
	_ = obj.Set("newId", func() string { return core.NewID() })
	_ = obj.Set("now", func() string { return core.NowUTC() })
	_ = obj.Set("escapeHtml", func(s string) string { return html.EscapeString(s) })
	_ = obj.Set("renderMarkdown", RenderSafeMarkdown)

	// ctx.db()
	_ = obj.Set("db", func() map[string]any {
		return map[string]any{
			"prefix": rt.scopedDB.Prefix(),
			"table": func(name string) string {
				return rt.scopedDB.Table(name)
			},
			"query": func(query string, args ...any) []map[string]any {
				rows, err := rt.scopedDB.Query(query, args...)
				if err != nil {
					panic(rt.vm.NewGoError(err))
				}
				if rows == nil {
					return []map[string]any{}
				}
				return rows
			},
			"exec": func(query string, args ...any) int64 {
				n, err := rt.scopedDB.Exec(query, args...)
				if err != nil {
					panic(rt.vm.NewGoError(err))
				}
				return n
			},
		}
	})

	// ctx.http() — SSRF-guarded via core.NewSafeHTTPClient
	_ = obj.Set("http", func() map[string]any {
		doReq := func(method, rawURL, body string, headers map[string]any) map[string]any {
			if _, err := core.ValidateExternalURL(rawURL); err != nil {
				panic(rt.vm.NewGoError(err))
			}
			var respMap map[string]any
			var reqErr error
			rt.pauseTimerDuring(func() {
				client := core.NewSafeHTTPClient(10 * time.Second)
				var bodyReader io.Reader
				if body != "" {
					bodyReader = strings.NewReader(body)
				}
				req, err := http.NewRequest(strings.ToUpper(method), rawURL, bodyReader)
				if err != nil {
					reqErr = err
					return
				}
				req.Header.Set("User-Agent", "TypeDock-Plugin/"+slug)
				for k, v := range headers {
					req.Header.Set(k, fmt.Sprint(v))
				}
				resp, err := client.Do(req)
				if err != nil {
					reqErr = err
					return
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
				respHeaders := map[string]string{}
				for k, vals := range resp.Header {
					if len(vals) > 0 {
						respHeaders[strings.ToLower(k)] = vals[0]
					}
				}
				respMap = map[string]any{
					"status":  resp.StatusCode,
					"ok":      resp.StatusCode >= 200 && resp.StatusCode < 300,
					"body":    string(b),
					"headers": respHeaders,
				}
			})
			if reqErr != nil {
				panic(rt.vm.NewGoError(reqErr))
			}
			return respMap
		}
		return map[string]any{
			"get": func(rawURL string, headers ...map[string]any) map[string]any {
				var h map[string]any
				if len(headers) > 0 {
					h = headers[0]
				}
				return doReq(http.MethodGet, rawURL, "", h)
			},
			"post": func(rawURL, body string, headers ...map[string]any) map[string]any {
				var h map[string]any
				if len(headers) > 0 {
					h = headers[0]
				}
				return doReq(http.MethodPost, rawURL, body, h)
			},
			"request": func(opts map[string]any) map[string]any {
				method, _ := opts["method"].(string)
				if method == "" {
					method = http.MethodGet
				}
				rawURL, _ := opts["url"].(string)
				body, _ := opts["body"].(string)
				headers, _ := opts["headers"].(map[string]any)
				return doReq(method, rawURL, body, headers)
			},
		}
	})

	// ctx.cache()
	_ = obj.Set("cache", func() map[string]any {
		return map[string]any{
			"get": func(key string) any {
				v, ok := rt.manager.Cache.Get(slug, key)
				if !ok {
					return nil
				}
				return v
			},
			"set": func(key string, val any, ttlSec ...int) {
				ttl := 300
				if len(ttlSec) > 0 {
					ttl = ttlSec[0]
				}
				rt.manager.Cache.Set(slug, key, val, ttl)
			},
			"del": func(key string) {
				rt.manager.Cache.Delete(slug, key)
			},
		}
	})

	// ctx.log()
	_ = obj.Set("log", func() map[string]any {
		return map[string]any{
			"info": func(msg string) {
				if rt.logger != nil {
					rt.logger.Info(msg, "plugin", slug)
				}
			},
			"warn": func(msg string) {
				if rt.logger != nil {
					rt.logger.Warn(msg, "plugin", slug)
				}
			},
			"error": func(msg string) {
				if rt.logger != nil {
					rt.logger.Error(msg, "plugin", slug)
				}
			},
		}
	})

	// ctx.getSiteOption / ctx.setSiteOption (strictly scoped to own plugin.<slug>.* or public site.* metadata)
	_ = obj.Set("getSiteOption", func(key string, def ...any) any {
		if !isPluginAllowedSiteOption(slug, key) {
			panic(rt.vm.NewGoError(fmt.Errorf("plugin %q is not allowed to read site option %q", slug, key)))
		}
		if v, ok := rt.manager.Site.Get(key); ok && v != nil {
			return v
		}
		if len(def) > 0 {
			return def[0]
		}
		return nil
	})
	_ = obj.Set("setSiteOption", func(key string, val any) {
		// Force plugin writes into plugin.<slug>.* namespace unless already prefixed
		optKey := key
		prefix := "plugin." + slug + "."
		if !strings.HasPrefix(optKey, prefix) {
			optKey = prefix + strings.TrimPrefix(optKey, ".")
		}
		if err := rt.manager.Site.Set(optKey, val, "plugin:"+slug); err != nil {
			panic(rt.vm.NewGoError(err))
		}
	})
	_ = obj.Set("getOption", func(key string, def ...any) any {
		optKey := "plugin." + slug + "." + strings.TrimPrefix(key, ".")
		if v, ok := rt.manager.Site.Get(optKey); ok && v != nil {
			return v
		}
		if len(def) > 0 {
			return def[0]
		}
		return nil
	})
	_ = obj.Set("setOption", func(key string, val any) {
		optKey := "plugin." + slug + "." + strings.TrimPrefix(key, ".")
		if err := rt.manager.Site.Set(optKey, val, "plugin:"+slug); err != nil {
			panic(rt.vm.NewGoError(err))
		}
	})

	// Cross-plugin capability bus:
	// ctx.hasCapability(name), ctx.registerCapabilityHandler(name, fn), ctx.callCapability(name, payload)
	_ = obj.Set("hasCapability", func(name string) bool {
		return rt.manager.HasCapability(name)
	})
	regCap := func(name string, fn goja.Callable) {
		rt.manager.RegisterCapabilityHandler(slug, name, func(payload map[string]any) (any, error) {
			var result any
			err := rt.withTimeout(func() error {
				val, callErr := fn(goja.Undefined(), rt.vm.ToValue(payload))
				if callErr != nil {
					return callErr
				}
				if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
					result = val.Export()
				}
				return nil
			})
			return result, err
		})
	}
	_ = obj.Set("registerCapabilityHandler", regCap)
	_ = obj.Set("registerCapability", regCap)
	_ = obj.Set("base64Encode", func(s string) string {
		return base64.StdEncoding.EncodeToString([]byte(s))
	})
	_ = obj.Set("base64Decode", func(s string) string {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		if err != nil {
			panic(rt.vm.NewGoError(err))
		}
		return string(b)
	})
	_ = obj.Set("callCapability", func(name string, payload ...map[string]any) any {
		var p map[string]any
		if len(payload) > 0 {
			p = payload[0]
		}
		var res any
		var callErr error
		rt.pauseTimerDuring(func() {
			res, callErr = rt.manager.callCapabilityFrom(slug, name, p)
		})
		if callErr != nil {
			panic(rt.vm.NewGoError(callErr))
		}
		return res
	})

	// ctx.registerRoute(method, subPath, fn) -> /plugins/<slug>/<subPath>
	_ = obj.Set("registerRoute", func(method, subPath string, fn goja.Callable) {
		rt.manager.addPublicRoute(slug, method, subPath, rt.wrapHTTPCallable(fn, false))
	})

	// ctx.registerAdminRoute(method, subPath, fn) -> /admin/plugins/<slug>/_frame/<subPath>
	_ = obj.Set("registerAdminRoute", func(method, subPath string, fn goja.Callable) {
		rt.manager.addAdminRoute(slug, method, subPath, rt.wrapHTTPCallable(fn, true))
	})

	// ctx.registerAdminMenu(label, subPath?)
	_ = obj.Set("registerAdminMenu", func(label string, subPath ...string) {
		p := "/admin/plugins/" + slug
		if len(subPath) > 0 && strings.Trim(subPath[0], "/") != "" {
			p += "/" + strings.Trim(subPath[0], "/")
		}
		rt.manager.addAdminMenu(AdminMenuItem{
			PluginSlug: slug,
			Label:      label,
			Path:       p,
		})
	})

	// ctx.registerComponent(type, label, renderFn[, meta])
	registerComp := func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 3 {
			panic(rt.vm.NewTypeError("registerComponent requires (type, label, renderFn[, meta])"))
		}
		compType := call.Arguments[0].String()
		label := call.Arguments[1].String()
		fn, ok := goja.AssertFunction(call.Arguments[2])
		if !ok {
			panic(rt.vm.NewTypeError("registerComponent 3rd argument must be a render function"))
		}
		def := &component.Definition{
			Type:        compType,
			Label:       label,
			Description: "Provided by plugin " + rt.manifest.Name,
			RenderDirect: func(rc *component.RenderContext, params map[string]any) (string, error) {
				var htmlOut string
				err := rt.withTimeout(func() error {
					ctxArg := map[string]any{
						"pageType":    rc.PageType,
						"origin":      rc.Origin,
						"basePath":    rc.BasePath,
						"currentPath": rc.CurrentPath,
						"currentUrl":  rc.AbsoluteURL(rc.CurrentPath),
						"query":       rc.Query,
						"addJsonLd": func(node map[string]any) {
							if rc == nil || len(node) == 0 {
								return
							}
							raw, err := json.Marshal(node)
							if err != nil || len(raw) > maxPluginJSONLDBytes {
								return
							}
							var clean map[string]any
							if json.Unmarshal(raw, &clean) == nil {
								rc.AddJSONLD(clean)
							}
						},
					}
					if rc.Post != nil {
						postPath := rc.PostPath(rc.Post)
						ctxArg["post"] = map[string]any{
							"id":      rc.Post.ID,
							"title":   rc.Post.Title,
							"slug":    rc.Post.Slug,
							"excerpt": rc.Post.Excerpt,
							"url":     rc.AbsoluteURL(postPath),
						}
					}
					val, callErr := fn(goja.Undefined(), rt.vm.ToValue(params), rt.vm.ToValue(ctxArg))
					if callErr != nil {
						return callErr
					}
					if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
						htmlOut = val.String()
					}
					return nil
				})
				return htmlOut, err
			},
		}
		if len(call.Arguments) >= 4 && !goja.IsUndefined(call.Arguments[3]) && !goja.IsNull(call.Arguments[3]) {
			if meta, ok := call.Arguments[3].Export().(map[string]any); ok {
				applyPluginComponentMeta(def, meta)
			}
		}
		rt.manager.addComponent(slug, def)
		return goja.Undefined()
	}
	_ = obj.Set("registerComponent", registerComp)
	_ = obj.Set("registerBlock", registerComp)

	// ctx.registerSourceProvider(key, spec) — registers an External Source v2 provider
	_ = obj.Set("registerSourceProvider", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			panic(rt.vm.NewTypeError("registerSourceProvider requires (key, spec)"))
		}
		key := call.Arguments[0].String()
		if err := rt.registerJSSourceProvider(key, call.Arguments[1]); err != nil {
			panic(rt.vm.NewGoError(err))
		}
		return goja.Undefined()
	})

	// ctx.addRedirectResolver(fn)
	_ = obj.Set("addRedirectResolver", func(fn goja.Callable) {
		rt.manager.addRedirectResolver(slug, func(reqPath string, r *http.Request) *RedirectMatch {
			var match *RedirectMatch
			_ = rt.withTimeout(func() error {
				val, err := fn(goja.Undefined(), rt.vm.ToValue(reqPath), rt.vm.ToValue(r.URL.RawQuery))
				if err != nil || val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
					return err
				}
				if exported, ok := val.Export().(map[string]any); ok {
					target, _ := exported["target"].(string)
					if target == "" {
						target, _ = exported["to"].(string)
					}
					if target != "" {
						status := http.StatusFound
						switch sv := exported["status"].(type) {
						case int64:
							status = int(sv)
						case float64:
							status = int(sv)
						case int:
							status = sv
						}
						if status < 300 || status > 399 {
							status = http.StatusFound
						}
						match = &RedirectMatch{Target: target, Status: status}
					}
				}
				return nil
			})
			return match
		})
	})

	// Scoped slot helpers (plugins can only manage placements for components they registered)
	_ = obj.Set("listThemeSlots", func() []map[string]any {
		var opts []ThemeSlotOption
		if rt.manager.ListThemeSlots != nil {
			opts = rt.manager.ListThemeSlots()
		}
		if len(opts) == 0 {
			opts = []ThemeSlotOption{
				{Key: "after_content", Label: "After Content"},
				{Key: "sidebar", Label: "Sidebar"},
				{Key: "footer_widgets", Label: "Footer Widgets"},
			}
		}
		out := make([]map[string]any, 0, len(opts))
		for _, o := range opts {
			out = append(out, map[string]any{"key": o.Key, "label": o.Label})
		}
		return out
	})

	_ = obj.Set("listSlotPlacements", func(compType string) []map[string]any {
		out := []map[string]any{}
		if rt.manager.Slots == nil || !rt.manager.ownsComponent(slug, compType) {
			return out
		}
		all, err := rt.manager.Slots.ListAll()
		if err != nil {
			return out
		}
		for _, pl := range all {
			if pl.ComponentType == compType {
				out = append(out, map[string]any{
					"id":        pl.ID,
					"slot":      pl.SlotName,
					"component": pl.ComponentType,
					"sortOrder": pl.SortOrder,
				})
			}
		}
		return out
	})

	_ = obj.Set("addToSlot", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 || rt.manager.Slots == nil {
			return rt.vm.ToValue(map[string]any{"ok": false, "error": "invalid arguments"})
		}
		slotName := strings.TrimSpace(call.Arguments[0].String())
		compType := strings.TrimSpace(call.Arguments[1].String())
		sortOrder := 0
		if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) && !goja.IsNull(call.Arguments[2]) {
			sortOrder = int(call.Arguments[2].ToInteger())
		}
		if slotName == "" || !rt.manager.ownsComponent(slug, compType) {
			return rt.vm.ToValue(map[string]any{"ok": false, "error": "unauthorized or empty slot/component"})
		}
		existing, _ := rt.manager.Slots.ListBySlot(slotName)
		for _, pl := range existing {
			if pl.ComponentType == compType {
				return rt.vm.ToValue(map[string]any{"ok": true, "id": pl.ID, "alreadyExists": true})
			}
		}
		pl, err := rt.manager.Slots.Add(slotName, compType, nil, sortOrder, component.SlotConditions{})
		if err != nil {
			return rt.vm.ToValue(map[string]any{"ok": false, "error": err.Error()})
		}
		return rt.vm.ToValue(map[string]any{"ok": true, "id": pl.ID})
	})

	_ = obj.Set("removeFromSlot", func(placementID string) map[string]any {
		if rt.manager.Slots == nil || strings.TrimSpace(placementID) == "" {
			return map[string]any{"ok": false}
		}
		all, err := rt.manager.Slots.ListAll()
		if err != nil {
			return map[string]any{"ok": false}
		}
		for _, pl := range all {
			if pl.ID == placementID && rt.manager.ownsComponent(slug, pl.ComponentType) {
				if err := rt.manager.Slots.Delete(pl.ID); err != nil {
					return map[string]any{"ok": false, "error": err.Error()}
				}
				return map[string]any{"ok": true}
			}
		}
		return map[string]any{"ok": false, "error": "placement not found"}
	})

	// Mail helpers (powered by Site Mail Settings; pauses CPU timeout during SMTP/sendmail I/O)
	_ = obj.Set("mailConfigured", func() bool {
		return rt.manager.Mail != nil && rt.manager.Mail.IsConfigured()
	})
	_ = obj.Set("defaultNotifyEmail", func() string {
		if rt.manager.Mail == nil {
			return ""
		}
		return rt.manager.Mail.DefaultNotifyEmail()
	})
	_ = obj.Set("sendMail", func(opts map[string]any) map[string]any {
		if rt.manager.Mail == nil || !rt.manager.Mail.IsConfigured() {
			return map[string]any{"ok": false, "skipped": true, "error": "mail transport not configured"}
		}
		var toList []string
		switch tv := opts["to"].(type) {
		case string:
			if strings.TrimSpace(tv) != "" {
				toList = []string{tv}
			}
		case []any:
			for _, item := range tv {
				if str := strings.TrimSpace(fmt.Sprint(item)); str != "" {
					toList = append(toList, str)
				}
			}
		}
		subj, _ := opts["subject"].(string)
		body, _ := opts["body"].(string)
		replyTo, _ := opts["replyTo"].(string)
		var sendErr error
		rt.pauseTimerDuring(func() {
			sendErr = rt.manager.Mail.Send(mail.Message{
				To:      toList,
				ReplyTo: replyTo,
				Subject: subj,
				Body:    body,
			})
		})
		if sendErr != nil {
			if rt.logger != nil {
				rt.logger.Warn("plugin sendMail failed", "plugin", slug, "err", sendErr)
			}
			return map[string]any{"ok": false, "error": sendErr.Error()}
		}
		return map[string]any{"ok": true}
	})

	return obj
}

func applyPluginComponentMeta(def *component.Definition, meta map[string]any) {
	if icon, ok := meta["icon"].(string); ok && strings.TrimSpace(icon) != "" {
		def.Icon = strings.TrimSpace(icon)
	}
	if desc, ok := meta["description"].(string); ok && strings.TrimSpace(desc) != "" {
		def.Description = strings.TrimSpace(desc)
	}
	if placeRaw, ok := meta["placeable"].([]any); ok && len(placeRaw) > 0 {
		for _, item := range placeRaw {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				def.Placeable = append(def.Placeable, strings.TrimSpace(s))
			}
		}
	}
	if dp, ok := meta["defaultParams"].(map[string]any); ok && len(dp) > 0 {
		def.DefaultParams = dp
	}
	if paramsRaw, ok := meta["params"].([]any); ok {
		for _, item := range paramsRaw {
			pm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := pm["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			label, _ := pm["label"].(string)
			if strings.TrimSpace(label) == "" {
				label = name
			}
			pType, _ := pm["type"].(string)
			if strings.TrimSpace(pType) == "" {
				pType = "text"
			}
			hint, _ := pm["hint"].(string)
			spec := component.ParamSpec{
				Name:    name,
				Label:   label,
				Type:    pType,
				Default: pm["default"],
				Hint:    hint,
			}
			if optsRaw, ok := pm["options"].([]any); ok {
				for _, opt := range optsRaw {
					switch ov := opt.(type) {
					case string:
						spec.Options = append(spec.Options, component.ParamOption{Value: ov, Label: ov})
					case map[string]any:
						val := fmt.Sprint(ov["value"])
						lbl, _ := ov["label"].(string)
						if lbl == "" {
							lbl = val
						}
						spec.Options = append(spec.Options, component.ParamOption{Value: val, Label: lbl})
					}
				}
			}
			def.Params = append(def.Params, spec)
		}
	}
}

func (rt *JSRuntime) wrapHTTPCallable(fn goja.Callable, isAdmin bool) RouteHandler {
	return func(w http.ResponseWriter, r *http.Request) {
		reqMap := buildJSRequest(w, r)
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		var outVal goja.Value
		err := rt.withTimeout(func() error {
			var callErr error
			outVal, callErr = fn(goja.Undefined(), rt.vm.ToValue(reqMap))
			return callErr
		})
		if err != nil {
			if rt.logger != nil {
				rt.logger.Error("plugin route error", "plugin", rt.manifest.Slug, "path", r.URL.Path, "err", err)
			}
			http.Error(w, "Plugin execution error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if isAdmin {
			csp := rt.manifest.AdminCSP
			if csp == "" {
				csp = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; frame-ancestors 'self'"
			}
			w.Header().Set("Content-Security-Policy", csp)
		}
		writeJSResponse(w, r, outVal)
	}
}

func buildJSRequest(w http.ResponseWriter, r *http.Request) map[string]any {
	queryMap := map[string]string{}
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			queryMap[k] = vals[0]
		}
	}
	formMap := map[string]string{}
	var rawBody string
	var jsonBody any

	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
		const maxPluginBody = 2 << 20
		r.Body = http.MaxBytesReader(w, r.Body, maxPluginBody)
		ct := r.Header.Get("Content-Type")
		if strings.HasPrefix(ct, "multipart/form-data") {
			_ = r.ParseMultipartForm(maxPluginBody)
			for k, vals := range r.Form {
				if len(vals) > 0 {
					formMap[k] = vals[0]
				}
			}
		} else if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			_ = r.ParseForm()
			for k, vals := range r.Form {
				if len(vals) > 0 {
					formMap[k] = vals[0]
				}
			}
		} else {
			b, _ := io.ReadAll(io.LimitReader(r.Body, maxPluginBody))
			rawBody = string(b)
			r.Body = io.NopCloser(bytes.NewReader(b))
			if strings.Contains(ct, "application/json") && len(b) > 0 {
				_ = json.Unmarshal(b, &jsonBody)
			}
		}
	}

	headers := map[string]string{}
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if lk == "cookie" || lk == "authorization" || lk == "proxy-authorization" {
			continue
		}
		if len(vals) > 0 {
			headers[lk] = vals[0]
		}
	}

	return map[string]any{
		"method":    r.Method,
		"path":      r.URL.Path,
		"query":     queryMap,
		"form":      formMap,
		"body":      rawBody,
		"json":      jsonBody,
		"headers":   headers,
		"csrfToken": auth.CSRFToken(r.Context()),
		"basePath":  core.BasePath(r.Context()),
		"ip":        core.ClientIP(r),
	}
}

func writeJSResponse(w http.ResponseWriter, r *http.Request, val goja.Value) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	exported := val.Export()
	if s, ok := exported.(string); ok {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s))
		return
	}
	m, ok := exported.(map[string]any)
	if !ok {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fmt.Sprint(exported)))
		return
	}

	if hdrs, ok := m["headers"].(map[string]any); ok {
		for k, v := range hdrs {
			w.Header().Set(k, fmt.Sprint(v))
		}
	}
	if redir, ok := m["redirect"].(string); ok && redir != "" {
		status := http.StatusFound
		if sc, ok := toInt(m["status"]); ok && sc >= 300 && sc < 400 {
			status = sc
		}
		http.Redirect(w, r, redir, status)
		return
	}
	status := http.StatusOK
	if sc, ok := toInt(m["status"]); ok && sc >= 100 && sc < 600 {
		status = sc
	}
	if jsonVal, hasJSON := m["json"]; hasJSON {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(jsonVal)
		return
	}
	ct, _ := m["contentType"].(string)
	if ct == "" {
		ct = "text/html; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	if body, ok := m["body"].(string); ok {
		_, _ = w.Write([]byte(body))
	}
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

var ErrProvidesConflict = errors.New("plugin provides capability already owned by another active plugin")
