package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/component"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
	"github.com/typedock/typedock/internal/mail"
)

const (
	DefaultJSTimeout         = 200 * time.Millisecond
	DefaultMaxWallTime       = 15 * time.Second
	defaultPluginDBTimeout   = 5 * time.Second
	defaultPluginMailTimeout = 15 * time.Second
	defaultPluginHTTPTimeout = 10 * time.Second
	minPluginHTTPTimeout     = 1 * time.Second
	maxPluginHTTPTimeout     = 15 * time.Second
	maxPluginJSONLDBytes     = 64 * 1024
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
	"seo.default_robots":       true,
	"seo.default_og_image":     true,
	"seo.twitter_handle":       true,
	"seo.robots_disallow_all":  true,
	"seo.robots_txt":           true,
	"seo.llms_txt":             true,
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
	kv       *PluginKV
	locales  i18n.Files
	timeout  time.Duration
	maxWall  time.Duration
	logger   *slog.Logger

	mu             sync.Mutex
	vm             *goja.Runtime
	timerMu        sync.Mutex
	activeTimer    *time.Timer
	activeCancel   *atomic.Bool
	activeCtx      context.Context
	activeTimeout  time.Duration
	activeMaxWall  time.Duration
	wallDeadline   time.Time
	remaining      time.Duration
	timerStartedAt time.Time
	pauseDepth     int
	interrupted    atomic.Bool
	interruptMsg   string
}

func newJSRuntime(m *Manifest, mgr *Manager, timeout time.Duration) *JSRuntime {
	if timeout <= 0 {
		timeout = DefaultJSTimeout
	}
	return &JSRuntime{
		manifest: m,
		manager:  mgr,
		kv:       NewPluginKV(mgr.DB, m.Slug),
		timeout:  timeout,
		maxWall:  DefaultMaxWallTime,
		logger:   mgr.Logger,
	}
}

func (rt *JSRuntime) withTimeout(fn func() error) error {
	return rt.withBudgetsContext(context.Background(), rt.timeout, rt.maxWall, fn)
}

func (rt *JSRuntime) withBudgets(cpuDur, wallDur time.Duration, fn func() error) error {
	return rt.withBudgetsContext(context.Background(), cpuDur, wallDur, fn)
}

func (rt *JSRuntime) withBudgetsContext(parentCtx context.Context, cpuDur, wallDur time.Duration, fn func() error) (err error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if isPluginActiveInContext(parentCtx, rt.manifest.Slug) {
		return fmt.Errorf("plugin %q re-entrant invocation blocked", rt.manifest.Slug)
	}
	if ctxErr := parentCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return errors.New(rt.wallTimeoutMessage())
		}
		return ctxErr
	}
	if cpuDur <= 0 {
		cpuDur = rt.timeout
	}
	if cpuDur <= 0 {
		cpuDur = DefaultJSTimeout
	}
	if wallDur <= 0 {
		wallDur = rt.maxWall
	}
	if wallDur <= 0 {
		wallDur = DefaultMaxWallTime
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()

	if ctxErr := parentCtx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return errors.New(rt.wallTimeoutMessage())
		}
		return ctxErr
	}

	now := time.Now()
	wallDeadline := now.Add(wallDur)
	activeWall := wallDur
	if pd, ok := parentCtx.Deadline(); ok && pd.Before(wallDeadline) {
		wallDeadline = pd
		rem := pd.Sub(now)
		if rem <= 0 {
			return errors.New(rt.wallTimeoutMessage())
		}
		activeWall = rem.Round(time.Millisecond)
		if activeWall <= 0 {
			activeWall = time.Millisecond
		}
	}

	runCtx, runCancel := context.WithDeadline(withActivePlugin(parentCtx, rt.manifest.Slug), wallDeadline)
	rt.activeCtx = runCtx
	rt.activeTimeout = cpuDur
	rt.activeMaxWall = activeWall
	rt.wallDeadline = wallDeadline
	rt.remaining = cpuDur
	rt.pauseDepth = 0
	rt.timerMu.Lock()
	rt.interrupted.Store(false)
	rt.interruptMsg = ""
	rt.vm.ClearInterrupt()
	rt.timerMu.Unlock()
	rt.startTimerLocked(cpuDur)

	defer func() {
		rt.stopTimerLocked()
		runCancel()
		rt.timerMu.Lock()
		wasInterrupted := rt.interrupted.Load()
		intMsg := rt.interruptMsg
		rt.interrupted.Store(false)
		rt.interruptMsg = ""
		rt.vm.ClearInterrupt()
		rt.timerMu.Unlock()

		rt.activeCtx = nil
		rt.activeTimeout = 0
		rt.activeMaxWall = 0
		rt.wallDeadline = time.Time{}
		rt.remaining = 0
		rt.pauseDepth = 0

		if rec := recover(); rec != nil {
			err = fmt.Errorf("plugin %q panic: %v", rt.manifest.Slug, rec)
			return
		}
		if err == nil && wasInterrupted && intMsg != "" {
			err = errors.New(intMsg)
		}
	}()
	err = fn()
	return err
}

func (rt *JSRuntime) cpuTimeoutMessage() string {
	budget := rt.activeTimeout
	if budget <= 0 {
		budget = rt.timeout
	}
	if budget <= 0 {
		budget = DefaultJSTimeout
	}
	return fmt.Sprintf("plugin execution timeout (%s)", budget)
}

func (rt *JSRuntime) wallTimeoutMessage() string {
	wall := rt.activeMaxWall
	if wall <= 0 {
		wall = rt.maxWall
	}
	if wall <= 0 {
		wall = DefaultMaxWallTime
	}
	return fmt.Sprintf("plugin wall-clock timeout (%s)", wall)
}

func (rt *JSRuntime) triggerInterrupt(msg string) {
	rt.timerMu.Lock()
	defer rt.timerMu.Unlock()
	if rt.interrupted.Load() {
		return
	}
	rt.interrupted.Store(true)
	rt.interruptMsg = msg
	rt.vm.Interrupt(msg)
}

func (rt *JSRuntime) startTimerLocked(d time.Duration) {
	rt.stopTimerLocked()
	msg := rt.cpuTimeoutMessage()
	if !rt.wallDeadline.IsZero() {
		wallLeft := time.Until(rt.wallDeadline)
		if wallLeft <= 0 {
			rt.triggerInterrupt(rt.wallTimeoutMessage())
			return
		}
		if d <= 0 || wallLeft < d {
			d = wallLeft
			msg = rt.wallTimeoutMessage()
		}
	}
	if d <= 0 {
		rt.triggerInterrupt(msg)
		return
	}
	token := &atomic.Bool{}
	rt.timerMu.Lock()
	rt.activeCancel = token
	rt.timerStartedAt = time.Now()
	rt.activeTimer = time.AfterFunc(d, func() {
		rt.timerMu.Lock()
		defer rt.timerMu.Unlock()
		if token.Load() || rt.interrupted.Load() {
			return
		}
		rt.interrupted.Store(true)
		rt.interruptMsg = msg
		rt.vm.Interrupt(msg)
	})
	rt.timerMu.Unlock()
}

func (rt *JSRuntime) stopTimerLocked() {
	rt.timerMu.Lock()
	if rt.activeCancel != nil {
		rt.activeCancel.Store(true)
		rt.activeCancel = nil
	}
	if rt.activeTimer != nil {
		rt.activeTimer.Stop()
		rt.activeTimer = nil
	}
	rt.timerMu.Unlock()
}

// ioContext returns a context derived from rt.activeCtx (preserving the active
// plugin call stack and parent cancellation) bounded by min(capDur, remaining
// wall-clock budget) along with the effective duration. Returns ok=false if the
// VM is already interrupted or the total wall-clock ceiling has been reached.
func (rt *JSRuntime) ioContext(capDur time.Duration) (context.Context, context.CancelFunc, time.Duration, bool) {
	if rt.interrupted.Load() {
		return nil, nil, 0, false
	}
	base := rt.activeCtx
	if base == nil {
		base = context.Background()
	}
	if baseErr := base.Err(); baseErr != nil {
		if errors.Is(baseErr, context.DeadlineExceeded) {
			rt.triggerInterrupt(rt.wallTimeoutMessage())
		} else {
			rt.triggerInterrupt(fmt.Sprintf("plugin execution canceled: %v", baseErr))
		}
		return nil, nil, 0, false
	}
	now := time.Now()
	var deadline time.Time
	if capDur > 0 {
		deadline = now.Add(capDur)
	}
	if !rt.wallDeadline.IsZero() {
		if !rt.wallDeadline.After(now) {
			rt.triggerInterrupt(rt.wallTimeoutMessage())
			return nil, nil, 0, false
		}
		if deadline.IsZero() || rt.wallDeadline.Before(deadline) {
			deadline = rt.wallDeadline
		}
	}
	if deadline.IsZero() {
		ctx, cancel := context.WithCancel(base)
		return ctx, cancel, 0, true
	}
	eff := time.Until(deadline)
	if eff <= 0 {
		eff = time.Millisecond
	}
	ctx, cancel := context.WithDeadline(base, deadline)
	return ctx, cancel, eff, true
}

// pauseTimerDuring pauses the JS CPU timeout during bounded Go I/O (ctx.http(),
// ctx.db(), option lookups, api.fetch(), event dispatch), charging only elapsed
// JS CPU time against the remaining CPU budget while still enforcing the hard
// wall-clock ceiling (rt.wallDeadline). If the VM was already interrupted or the
// wall-clock ceiling has expired, fn is skipped so no stale side-effecting I/O runs.
func (rt *JSRuntime) pauseTimerDuring(fn func()) {
	if rt.activeTimeout <= 0 {
		fn()
		return
	}
	if rt.interrupted.Load() {
		return
	}
	rt.pauseDepth++
	if rt.pauseDepth == 1 {
		elapsed := time.Since(rt.timerStartedAt)
		const minCharge = 10 * time.Microsecond
		if elapsed < minCharge {
			elapsed = minCharge
		}
		rt.stopTimerLocked()
		if rt.interrupted.Load() {
			rt.pauseDepth--
			return
		}
		rt.remaining -= elapsed
		if rt.remaining <= 0 {
			rt.remaining = 0
			rt.triggerInterrupt(rt.cpuTimeoutMessage())
			rt.pauseDepth--
			return
		}
		if !rt.wallDeadline.IsZero() && time.Until(rt.wallDeadline) <= 0 {
			rt.triggerInterrupt(rt.wallTimeoutMessage())
			rt.pauseDepth--
			return
		}
	}
	defer func() {
		rt.pauseDepth--
		if rt.pauseDepth == 0 && !rt.interrupted.Load() {
			if !rt.wallDeadline.IsZero() && time.Until(rt.wallDeadline) <= 0 {
				rt.triggerInterrupt(rt.wallTimeoutMessage())
				return
			}
			rt.startTimerLocked(rt.remaining)
		}
	}()
	fn()
}

// Load reads and executes the plugin's JS entrypoint and calls `init(ctx)` / `boot(ctx)` if exported.
func (rt *JSRuntime) Load() error {
	entryPath, err := resolveContainedPluginPath(rt.manifest.Dir, rt.manifest.Entry)
	if err != nil {
		return fmt.Errorf("invalid plugin entry %s: %w", rt.manifest.Entry, err)
	}
	src, err := os.ReadFile(entryPath)
	if err != nil {
		return fmt.Errorf("read plugin entry %s: %w", entryPath, err)
	}

	if len(rt.manifest.Migrations) > 0 && rt.logger != nil {
		rt.logger.Warn("ignoring deprecated plugin SQL migrations; use ctx.kv instead", "plugin", rt.manifest.Slug)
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

func (rt *JSRuntime) publicLocale(locale string) string {
	if locale = i18n.Normalize(locale); locale != "" {
		return locale
	}
	if rt.manager.Site != nil {
		if locale := i18n.Normalize(rt.manager.Site.Info().Language); locale != "" {
			return locale
		}
	}
	return "en"
}

func (rt *JSRuntime) translator(locale string) i18n.Translator {
	if rt.manifest.Dir == "" {
		return nil
	}
	dir, err := resolveContainedPluginPath(rt.manifest.Dir, "locales")
	if err != nil {
		return nil
	}
	return rt.locales.Translator(dir, locale)
}

func (rt *JSRuntime) componentCallback(fn goja.Callable) func(rc *component.RenderContext, params map[string]any) (string, error) {
	return func(rc *component.RenderContext, params map[string]any) (string, error) {
		var out string
		ctx := context.Background()
		if rc != nil && rc.Request != nil {
			ctx = rc.Request.Context()
		}
		err := rt.withBudgetsContext(ctx, rt.timeout, rt.maxWall, func() error {
			ctxArg := rt.componentRenderContextArg(rc)
			val, callErr := fn(goja.Undefined(), rt.vm.ToValue(params), rt.vm.ToValue(ctxArg))
			if callErr != nil {
				return callErr
			}
			if val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
				out = val.String()
			}
			return nil
		})
		return out, err
	}
}

func (rt *JSRuntime) componentRenderContextArg(rc *component.RenderContext) map[string]any {
	if rc == nil {
		rc = &component.RenderContext{}
	}
	locale := rt.publicLocale(rc.Locale)
	translate := rt.translator(locale)
	ctxArg := map[string]any{
		"locale": locale,
		"t": func(key string, vars ...map[string]any) string {
			return translate.Text(key, translationVars(vars))
		},
		"isFallback":   rc.FallbackFrom != "",
		"fallbackFrom": rc.FallbackFrom,
		"pageType":     rc.PageType,
		"origin":       rc.Origin,
		"basePath":     rc.BasePath,
		"currentPath":  rc.CurrentPath,
		"currentUrl":   rc.AbsoluteURL(rc.CurrentPath),
		"query":        rc.Query,
		"addJsonLd": func(node map[string]any) {
			if len(node) == 0 {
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
			"id":           rc.Post.ID,
			"title":        rc.Post.Title,
			"slug":         rc.Post.Slug,
			"excerpt":      rc.Post.Excerpt,
			"url":          rc.AbsoluteURL(postPath),
			"updated_at":   rc.Post.UpdatedAt,
			"published_at": rc.Post.PublishedAt,
		}
	}
	return ctxArg
}

func (rt *JSRuntime) buildContextObject() *goja.Object {
	obj := rt.vm.NewObject()
	slug := rt.manifest.Slug

	_ = obj.Set("slug", slug)
	if err := obj.Set("t", func(locale, key string, vars ...map[string]any) string {
		return rt.translator(locale).Text(key, translationVars(vars))
	}); err != nil {
		slog.Warn("failed to bind ctx.t", "plugin", slug, "err", err)
	}
	_ = obj.Set("newId", func() string { return core.NewID() })
	_ = obj.Set("now", func() string { return core.NowUTC() })
	_ = obj.Set("escapeHtml", func(s string) string { return html.EscapeString(s) })
	_ = obj.Set("renderMarkdown", RenderSafeMarkdown)

	// ctx.db() has been removed for security; plugins must use ctx.kv for isolated persistent storage.
	if err := obj.Set("db", func() any {
		if rt.logger != nil {
			rt.logger.Warn("plugin attempted to use removed ctx.db(); migrate to ctx.kv", "plugin", slug)
		}
		panic(rt.vm.NewGoError(errors.New("ctx.db() has been removed for security; use ctx.kv instead")))
	}); err != nil {
		slog.Warn("failed to bind ctx.db guard", "plugin", slug, "err", err)
	}

	// ctx.kv — parameterized, per-plugin isolated persistent key-value store (recommended over raw SQL)
	kvDelete := func(key string) bool {
		var deleted bool
		var err error
		rt.pauseTimerDuring(func() {
			dbCtx, cancel, _, ok := rt.ioContext(defaultPluginDBTimeout)
			if !ok {
				return
			}
			defer cancel()
			deleted, err = rt.kv.Delete(dbCtx, key)
		})
		if rt.interrupted.Load() {
			return false
		}
		if err != nil {
			panic(rt.vm.NewGoError(err))
		}
		return deleted
	}
	if err := obj.Set("kv", map[string]any{
		"get": func(key string) any {
			var val string
			var found bool
			var err error
			rt.pauseTimerDuring(func() {
				dbCtx, cancel, _, ok := rt.ioContext(defaultPluginDBTimeout)
				if !ok {
					return
				}
				defer cancel()
				val, found, err = rt.kv.Get(dbCtx, key)
			})
			if rt.interrupted.Load() {
				return nil
			}
			if err != nil {
				panic(rt.vm.NewGoError(err))
			}
			if !found {
				return nil
			}
			return val
		},
		"set": func(key string, val any) {
			var strVal string
			switch v := val.(type) {
			case nil:
				strVal = ""
			case string:
				strVal = v
			default:
				b, mErr := json.Marshal(v)
				if mErr != nil {
					panic(rt.vm.NewGoError(mErr))
				}
				strVal = string(b)
			}
			var err error
			rt.pauseTimerDuring(func() {
				dbCtx, cancel, _, ok := rt.ioContext(defaultPluginDBTimeout)
				if !ok {
					return
				}
				defer cancel()
				err = rt.kv.Set(dbCtx, key, strVal)
			})
			if rt.interrupted.Load() {
				return
			}
			if err != nil {
				panic(rt.vm.NewGoError(err))
			}
		},
		"delete": kvDelete,
		"del":    kvDelete,
		"list": func(args ...any) goja.Value {
			opts := KVListOptions{Limit: DefaultKVLimit}
			applyListOpts := func(m map[string]any) {
				if v, ok := m["prefix"]; ok && v != nil {
					opts.Prefix = fmt.Sprint(v)
				}
				if v, ok := m["limit"]; ok {
					if n, ok := toInt(v); ok && n > 0 {
						opts.Limit = n
					}
				}
				if v, ok := m["reverse"].(bool); ok && v {
					opts.Reverse = true
				}
				if v, ok := m["desc"].(bool); ok && v {
					opts.Reverse = true
				}
				if v, ok := m["cursor"]; ok && v != nil {
					opts.Cursor = fmt.Sprint(v)
				}
			}
			if len(args) >= 1 && args[0] != nil {
				if m, ok := args[0].(map[string]any); ok {
					applyListOpts(m)
				} else {
					opts.Prefix = fmt.Sprint(args[0])
				}
			}
			if len(args) >= 2 && args[1] != nil {
				if m, ok := args[1].(map[string]any); ok {
					applyListOpts(m)
				} else if n, ok := toInt(args[1]); ok && n > 0 {
					opts.Limit = n
				}
			}
			var entries []KVEntry
			var err error
			rt.pauseTimerDuring(func() {
				dbCtx, cancel, _, ok := rt.ioContext(defaultPluginDBTimeout)
				if !ok {
					return
				}
				defer cancel()
				entries, err = rt.kv.ListWithOptions(dbCtx, opts)
			})
			if rt.interrupted.Load() {
				return rt.vm.NewArray()
			}
			if err != nil {
				panic(rt.vm.NewGoError(err))
			}
			vals := make([]any, len(entries))
			for i, e := range entries {
				item := rt.vm.NewObject()
				if setErr := item.Set("key", e.Key); setErr != nil {
					panic(rt.vm.NewGoError(setErr))
				}
				if setErr := item.Set("value", e.Value); setErr != nil {
					panic(rt.vm.NewGoError(setErr))
				}
				if setErr := item.Set("updated_at", e.UpdatedAt); setErr != nil {
					panic(rt.vm.NewGoError(setErr))
				}
				vals[i] = item
			}
			return rt.vm.NewArray(vals...)
		},
	}); err != nil {
		slog.Warn("failed to bind ctx.kv", "plugin", slug, "err", err)
	}

	// ctx.http() — SSRF-guarded via core.NewSafeHTTPClient (URL DNS check + HTTP I/O both run with CPU timer paused)
	_ = obj.Set("http", func() map[string]any {
		doReq := func(method, rawURL, body string, headers map[string]any, timeout time.Duration) map[string]any {
			if timeout <= 0 {
				timeout = defaultPluginHTTPTimeout
			} else if timeout < minPluginHTTPTimeout {
				timeout = minPluginHTTPTimeout
			} else if timeout > maxPluginHTTPTimeout {
				timeout = maxPluginHTTPTimeout
			}
			var respMap map[string]any
			var reqErr error
			rt.pauseTimerDuring(func() {
				reqCtx, cancel, effTimeout, ok := rt.ioContext(timeout)
				if !ok {
					return
				}
				defer cancel()
				if err := rt.manager.validateExternalURLContext(reqCtx, rawURL); err != nil {
					reqErr = err
					return
				}
				client := rt.manager.newHTTPClient(effTimeout)
				var bodyReader io.Reader
				if body != "" {
					bodyReader = strings.NewReader(body)
				}
				req, err := http.NewRequestWithContext(reqCtx, strings.ToUpper(method), rawURL, bodyReader)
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
				defer func() {
					if closeErr := resp.Body.Close(); closeErr != nil && rt.logger != nil {
						rt.logger.Debug("plugin http body close failed", "plugin", slug, "err", closeErr)
					}
				}()
				b, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
				if readErr != nil {
					reqErr = readErr
					return
				}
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
			if rt.interrupted.Load() {
				return nil
			}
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
				return doReq(http.MethodGet, rawURL, "", h, 0)
			},
			"post": func(rawURL, body string, headers ...map[string]any) map[string]any {
				var h map[string]any
				if len(headers) > 0 {
					h = headers[0]
				}
				return doReq(http.MethodPost, rawURL, body, h, 0)
			},
			"request": func(opts map[string]any) map[string]any {
				method, _ := opts["method"].(string)
				if method == "" {
					method = http.MethodGet
				}
				rawURL, _ := opts["url"].(string)
				body, _ := opts["body"].(string)
				headers, _ := opts["headers"].(map[string]any)
				var timeout time.Duration
				if ms, ok := toInt(opts["timeoutMs"]); ok && ms > 0 {
					timeout = time.Duration(ms) * time.Millisecond
				}
				return doReq(method, rawURL, body, headers, timeout)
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
		return rt.readOptionValue(key, def)
	})
	_ = obj.Set("setSiteOption", func(key string, val any) {
		// Force plugin writes into plugin.<slug>.* namespace unless already prefixed
		optKey := key
		prefix := "plugin." + slug + "."
		if !strings.HasPrefix(optKey, prefix) {
			optKey = prefix + strings.TrimPrefix(optKey, ".")
		}
		rt.writeOptionValue(optKey, slug, val)
	})
	_ = obj.Set("getOption", func(key string, def ...any) any {
		optKey := "plugin." + slug + "." + strings.TrimPrefix(key, ".")
		return rt.readOptionValue(optKey, def)
	})
	_ = obj.Set("setOption", func(key string, val any) {
		optKey := "plugin." + slug + "." + strings.TrimPrefix(key, ".")
		rt.writeOptionValue(optKey, slug, val)
	})

	// Cross-plugin capability bus:
	// ctx.hasCapability(name), ctx.registerCapabilityHandler(name, fn), ctx.callCapability(name, payload)
	_ = obj.Set("hasCapability", func(name string) bool {
		return rt.manager.HasCapability(name)
	})
	regCap := func(name string, fn goja.Callable) {
		capName := strings.TrimSpace(name)
		if !slices.Contains(rt.manifest.Provides, capName) {
			panic(rt.vm.NewGoError(fmt.Errorf("plugin %q must declare capability %q in plugin.json provides", slug, capName)))
		}
		if err := rt.manager.registerCapabilityHandlerContext(slug, capName, rt.wrapPayloadCallable(fn)); err != nil {
			panic(rt.vm.NewGoError(err))
		}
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
			capCtx, cancel, _, ok := rt.ioContext(0)
			if !ok {
				return
			}
			defer cancel()
			res, callErr = rt.manager.callCapabilityContext(capCtx, slug, name, p)
		})
		if rt.interrupted.Load() {
			return nil
		}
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
			Type:         compType,
			Label:        label,
			Description:  "Provided by plugin " + rt.manifest.Name,
			RenderDirect: rt.componentCallback(fn),
		}
		if len(call.Arguments) >= 4 && !goja.IsUndefined(call.Arguments[3]) && !goja.IsNull(call.Arguments[3]) {
			if metaObj := call.Arguments[3].ToObject(rt.vm); metaObj != nil {
				markdownVal := metaObj.Get("markdown")
				if markdownVal == nil {
					markdownVal = metaObj.Get("renderMarkdown")
				}
				if markdownVal != nil && !goja.IsUndefined(markdownVal) && !goja.IsNull(markdownVal) {
					if mdFn, ok := goja.AssertFunction(markdownVal); ok {
						def.RenderMarkdown = rt.componentCallback(mdFn)
					} else if mdText, ok := markdownVal.Export().(string); ok && strings.TrimSpace(mdText) != "" {
						def.RenderMarkdown = func(_ *component.RenderContext, _ map[string]any) (string, error) {
							return mdText, nil
						}
					}
				}
			}
			if meta, ok := call.Arguments[3].Export().(map[string]any); ok {
				applyPluginComponentMeta(def, meta)
			}
		}
		if err := rt.manager.addComponent(slug, def); err != nil {
			panic(rt.vm.NewGoError(err))
		}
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
			mailCtx, cancel, _, ok := rt.ioContext(defaultPluginMailTimeout)
			if !ok {
				return
			}
			defer cancel()
			sendErr = rt.manager.Mail.SendContext(mailCtx, mail.Message{
				To:      toList,
				ReplyTo: replyTo,
				Subject: subj,
				Body:    body,
			})
		})
		if rt.interrupted.Load() {
			return map[string]any{"ok": false, "error": "timeout"}
		}
		if sendErr != nil {
			if rt.logger != nil {
				rt.logger.Warn("plugin sendMail failed", "plugin", slug, "err", sendErr)
			}
			return map[string]any{"ok": false, "error": sendErr.Error()}
		}
		return map[string]any{"ok": true}
	})

	// Multi-subscriber event bus (non-exclusive 1-to-N hooks such as "form.submitted")
	setCtxProp := func(name string, val any) {
		if err := obj.Set(name, val); err != nil && rt.logger != nil {
			rt.logger.Warn("failed to bind plugin ctx property", "plugin", slug, "prop", name, "err", err)
		}
	}
	setCtxProp("on", func(event string, fn goja.Callable) {
		rt.manager.registerEventListenerContext(slug, event, rt.wrapPayloadCallable(fn))
	})
	setCtxProp("emit", func(event string, payload ...map[string]any) []map[string]any {
		event = strings.TrimSpace(event)
		if hostPostEvent(event) {
			panic(rt.vm.NewTypeError("content lifecycle events are emitted by TypeDock"))
		}
		var p map[string]any
		if len(payload) > 0 {
			p = payload[0]
		}
		var results []EventResult
		rt.pauseTimerDuring(func() {
			emitCtx, cancel, _, ok := rt.ioContext(0)
			if !ok {
				return
			}
			defer cancel()
			results = rt.manager.emitEventContext(emitCtx, slug, event, p)
		})
		if rt.interrupted.Load() {
			return []map[string]any{}
		}
		out := make([]map[string]any, 0, len(results))
		for _, r := range results {
			entry := map[string]any{
				"plugin": r.Plugin,
				"ok":     r.OK,
			}
			if r.Result != nil {
				entry["result"] = r.Result
			}
			if r.Error != "" {
				entry["error"] = r.Error
			}
			out = append(out, entry)
		}
		return out
	})
	setCtxProp("listListeners", func(event string) []map[string]any {
		infos := rt.manager.EventListeners(event)
		out := make([]map[string]any, 0, len(infos))
		for _, info := range infos {
			out = append(out, map[string]any{
				"slug": info.Slug,
				"name": info.Name,
			})
		}
		return out
	})

	// Persistent queue webhook helper (backed by internal/queue "webhook:dispatch" with retries)
	setCtxProp("queueAvailable", func() bool {
		return rt.manager != nil && rt.manager.Queue != nil
	})
	setCtxProp("enqueueWebhook", func(opts map[string]any) map[string]any {
		if opts == nil {
			return map[string]any{"ok": false, "error": "webhook options are required"}
		}
		rawURL, _ := opts["url"].(string)
		hdrs := map[string]string{}
		if hm, ok := opts["headers"].(map[string]any); ok {
			for k, v := range hm {
				if v != nil {
					hdrs[k] = fmt.Sprint(v)
				}
			}
		}
		var bodyBytes json.RawMessage
		if bodyVal, exists := opts["body"]; exists && bodyVal != nil {
			switch bv := bodyVal.(type) {
			case string:
				if json.Valid([]byte(bv)) {
					bodyBytes = json.RawMessage(bv)
				} else {
					encoded, err := json.Marshal(bv)
					if err != nil {
						return map[string]any{"ok": false, "error": err.Error()}
					}
					bodyBytes = encoded
				}
			default:
				encoded, err := json.Marshal(bv)
				if err != nil {
					return map[string]any{"ok": false, "error": err.Error()}
				}
				bodyBytes = encoded
			}
		}
		var jobID string
		var err error
		rt.pauseTimerDuring(func() {
			qCtx, cancel, _, ok := rt.ioContext(defaultPluginDBTimeout)
			if !ok {
				return
			}
			defer cancel()
			jobID, err = rt.manager.enqueueWebhookFrom(qCtx, slug, rawURL, hdrs, bodyBytes)
		})
		if rt.interrupted.Load() {
			return map[string]any{"ok": false, "error": "timeout"}
		}
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		return map[string]any{"ok": true, "id": jobID}
	})

	rt.registerReaderAPIs(obj, slug)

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

func (rt *JSRuntime) readOptionValue(optKey string, def []any) any {
	var v any
	var ok bool
	rt.pauseTimerDuring(func() {
		optCtx, cancel, _, ctxOK := rt.ioContext(defaultPluginDBTimeout)
		if !ctxOK {
			return
		}
		defer cancel()
		v, ok = rt.manager.Site.GetContext(optCtx, optKey)
	})
	if rt.interrupted.Load() {
		return nil
	}
	if ok && v != nil {
		return v
	}
	if len(def) > 0 {
		return def[0]
	}
	return nil
}

func (rt *JSRuntime) writeOptionValue(optKey, slug string, val any) {
	var err error
	rt.pauseTimerDuring(func() {
		optCtx, cancel, _, ok := rt.ioContext(defaultPluginDBTimeout)
		if !ok {
			return
		}
		defer cancel()
		err = rt.manager.Site.SetContext(optCtx, optKey, val, "plugin:"+slug)
	})
	if rt.interrupted.Load() {
		return
	}
	if err != nil {
		panic(rt.vm.NewGoError(err))
	}
}

func (rt *JSRuntime) wrapPayloadCallable(fn goja.Callable) contextPayloadHandler {
	return func(ctx context.Context, payload map[string]any) (any, error) {
		var result any
		err := rt.withBudgetsContext(ctx, rt.timeout, rt.maxWall, func() error {
			val, callErr := fn(goja.Undefined(), rt.vm.ToValue(payload))
			if callErr != nil {
				return callErr
			}
			exported, expErr := exportSafeJSValue(val)
			if expErr != nil {
				return expErr
			}
			result = exported
			return nil
		})
		return result, err
	}
}

func translationVars(vars []map[string]any) map[string]any {
	if len(vars) == 0 {
		return nil
	}
	return vars[0]
}

func (rt *JSRuntime) wrapHTTPCallable(fn goja.Callable, isAdmin bool) RouteHandler {
	return func(w http.ResponseWriter, r *http.Request) {
		reqMap := buildJSRequest(w, r)
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		callCtx := r.Context()
		if !isAdmin {
			callCtx = withHTTPContext(callCtx, w, r)
		}
		locale := i18n.Locale(callCtx)
		if !isAdmin {
			locale = rt.publicLocale(locale)
		} else if locale == "" {
			locale = "en"
		}
		translate := rt.translator(locale)
		reqMap["locale"] = locale
		reqMap["t"] = func(key string, vars ...map[string]any) string {
			return translate.Text(key, translationVars(vars))
		}
		var exported any
		err := rt.withBudgetsContext(callCtx, rt.timeout, rt.maxWall, func() error {
			outVal, callErr := fn(goja.Undefined(), rt.vm.ToValue(reqMap))
			if callErr != nil {
				return callErr
			}
			var expErr error
			exported, expErr = exportSafeJSValue(outVal)
			return expErr
		})
		if err != nil {
			if rt.logger != nil {
				rt.logger.Error("plugin route error", "plugin", rt.manifest.Slug, "path", r.URL.Path, "err", err)
			}
			var cfg *core.Config
			if rt.manager != nil {
				cfg = rt.manager.Config
			}
			http.Error(w, core.PublicError(cfg, "Plugin execution error", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if isAdmin {
			csp := rt.manifest.AdminCSP
			if csp == "" {
				csp = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; frame-ancestors 'self'"
			}
			w.Header().Set("Content-Security-Policy", csp)
		}
		writeJSResponse(w, r, exported)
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
	filesMap := map[string]map[string]any{}
	var rawBody string
	var jsonBody any

	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
		const maxPluginBody = 2 << 20
		const maxPluginFile = 1 << 20
		r.Body = http.MaxBytesReader(w, r.Body, maxPluginBody)
		ct := r.Header.Get("Content-Type")
		if strings.HasPrefix(ct, "multipart/form-data") {
			_ = r.ParseMultipartForm(maxPluginBody)
			for k, vals := range r.Form {
				if len(vals) > 0 {
					formMap[k] = vals[0]
				}
			}
			if r.MultipartForm != nil {
				for field, headers := range r.MultipartForm.File {
					if len(headers) == 0 {
						continue
					}
					fh := headers[0]
					f, err := fh.Open()
					if err != nil {
						continue
					}
					data, readErr := io.ReadAll(io.LimitReader(f, maxPluginFile))
					if closeErr := f.Close(); closeErr != nil {
						slog.Debug("close uploaded plugin file failed", "err", closeErr)
					}
					if readErr != nil {
						continue
					}
					filesMap[field] = map[string]any{
						"name": fh.Filename,
						"size": len(data),
						"text": string(data),
					}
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
		"files":     filesMap,
		"body":      rawBody,
		"json":      jsonBody,
		"headers":   headers,
		"csrfToken": auth.CSRFToken(r.Context()),
		"basePath":  core.BasePath(r.Context()),
		"ip":        core.ClientIP(r),
	}
}

const maxJSExportDepth = 64

// exportSafeJSValue extracts a Go-owned deep copy of a goja.Value while the VM lock
// is held, rejecting functions and overly nested/cyclic structures so callers never
// read shared VM memory outside the lock.
func exportSafeJSValue(val goja.Value) (any, error) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, nil
	}
	if _, isFn := goja.AssertFunction(val); isFn {
		return nil, errors.New("plugin return value must not contain functions")
	}
	return cloneSafeValue(val.Export(), 0)
}

func cloneSafeValue(v any, depth int) (any, error) {
	if depth > maxJSExportDepth {
		return nil, errors.New("plugin return value exceeds maximum nesting depth")
	}
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return x, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, mv := range x {
			cloned, err := cloneSafeValue(mv, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = cloned
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, sv := range x {
			cloned, err := cloneSafeValue(sv, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = cloned
		}
		return out, nil
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Func {
			return nil, errors.New("plugin return value must not contain functions")
		}
		if rv.Kind() == reflect.Map {
			out := make(map[string]any, rv.Len())
			iter := rv.MapRange()
			for iter.Next() {
				cloned, err := cloneSafeValue(iter.Value().Interface(), depth+1)
				if err != nil {
					return nil, err
				}
				out[fmt.Sprint(iter.Key().Interface())] = cloned
			}
			return out, nil
		}
		if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
			out := make([]any, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				cloned, err := cloneSafeValue(rv.Index(i).Interface(), depth+1)
				if err != nil {
					return nil, err
				}
				out[i] = cloned
			}
			return out, nil
		}
		return v, nil
	}
}

func writeJSResponse(w http.ResponseWriter, r *http.Request, exported any) {
	if exported == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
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
			if !isAllowedPluginResponseHeader(k) {
				continue
			}
			valStr := strings.ReplaceAll(strings.ReplaceAll(fmt.Sprint(v), "\r", ""), "\n", "")
			w.Header().Set(k, valStr)
		}
	}
	if redir, ok := m["redirect"].(string); ok && redir != "" {
		safeRedir := core.SanitizeSafeURL(redir, true)
		if safeRedir == "" {
			safeRedir = "/"
		}
		status := http.StatusFound
		if sc, ok := toInt(m["status"]); ok && sc >= 300 && sc < 400 {
			status = sc
		}
		http.Redirect(w, r, safeRedir, status)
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

func isAllowedPluginResponseHeader(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	if lk == "" || strings.ContainsAny(lk, "\r\n: ") {
		return false
	}
	switch lk {
	case "set-cookie",
		"content-security-policy",
		"content-security-policy-report-only",
		"x-frame-options",
		"strict-transport-security",
		"x-content-type-options",
		"referrer-policy",
		"permissions-policy",
		"cross-origin-opener-policy",
		"cross-origin-embedder-policy",
		"cross-origin-resource-policy",
		"location",
		"transfer-encoding",
		"content-length",
		"host":
		return false
	}
	return !strings.HasPrefix(lk, "access-control-")
}
