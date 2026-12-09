package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/queue"
)

type activePluginsKey struct{}

// withActivePlugin returns a child context that records slug in the active plugin call chain.
func withActivePlugin(ctx context.Context, slug string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return ctx
	}
	prev, _ := ctx.Value(activePluginsKey{}).(map[string]struct{})
	if _, already := prev[slug]; already {
		return ctx
	}
	next := make(map[string]struct{}, len(prev)+1)
	for k := range prev {
		next[k] = struct{}{}
	}
	next[slug] = struct{}{}
	return context.WithValue(ctx, activePluginsKey{}, next)
}

// isPluginActiveInContext reports whether slug is already executing anywhere in the current call chain.
func isPluginActiveInContext(ctx context.Context, slug string) bool {
	if ctx == nil {
		return false
	}
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return false
	}
	active, _ := ctx.Value(activePluginsKey{}).(map[string]struct{})
	_, ok := active[slug]
	return ok
}

type contextPayloadHandler func(ctx context.Context, payload map[string]any) (any, error)

// EventListener handles a published cross-plugin event (e.g. "form.submitted").
type EventListener func(payload map[string]any) (any, error)

// EventResult records the outcome of invoking a single event listener.
type EventResult struct {
	Plugin string `json:"plugin"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// EventListenerInfo identifies an active plugin subscribed to an event.
type EventListenerInfo struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type registeredEventListener struct {
	pluginSlug string
	fn         contextPayloadHandler
}

// On registers a non-exclusive event listener for this native plugin.
func (nc *NativeContext) On(event string, fn EventListener) {
	nc.Manager.RegisterEventListener(nc.Slug, event, fn)
}

// Emit publishes an event to all other plugins subscribed to the event name.
func (nc *NativeContext) Emit(event string, payload map[string]any) []EventResult {
	return nc.Manager.emitEventContext(context.Background(), nc.Slug, event, payload)
}

// BindQueue wires the persistent job queue into the plugin manager so plugins
// can enqueue asynchronous webhook delivery via ctx.enqueueWebhook().
func (m *Manager) BindQueue(q *queue.Queue) {
	if m == nil {
		return
	}
	m.Queue = q
}

// RegisterEventListener subscribes a plugin to a named event (non-exclusive, 1-to-N).
func (m *Manager) RegisterEventListener(slug, event string, fn EventListener) {
	if fn == nil {
		return
	}
	m.registerEventListenerContext(slug, event, func(_ context.Context, payload map[string]any) (any, error) {
		return fn(payload)
	})
}

func (m *Manager) registerEventListenerContext(slug, event string, fn contextPayloadHandler) {
	event = strings.TrimSpace(event)
	if event == "" || fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.eventListeners == nil {
		m.eventListeners = make(map[string][]registeredEventListener)
	}
	m.eventListeners[event] = append(m.eventListeners[event], registeredEventListener{
		pluginSlug: slug,
		fn:         fn,
	})
}

// EventListeners returns the distinct active plugins subscribed to an event, in registration order.
func (m *Manager) EventListeners(event string) []EventListenerInfo {
	event = strings.TrimSpace(event)
	m.mu.RLock()
	listeners := make([]registeredEventListener, len(m.eventListeners[event]))
	copy(listeners, m.eventListeners[event])
	m.mu.RUnlock()

	seen := make(map[string]bool, len(listeners))
	out := make([]EventListenerInfo, 0, len(listeners))
	for _, l := range listeners {
		if seen[l.pluginSlug] {
			continue
		}
		seen[l.pluginSlug] = true
		name := l.pluginSlug
		if man := m.ManifestBySlug(l.pluginSlug); man != nil && man.Name != "" {
			name = man.Name
		}
		out = append(out, EventListenerInfo{Slug: l.pluginSlug, Name: name})
	}
	return out
}

// EmitEvent publishes an event from Go core to all registered plugin listeners.
func (m *Manager) EmitEvent(event string, payload map[string]any) []EventResult {
	return m.emitEventContext(context.Background(), "", event, payload)
}

func (m *Manager) emitEventContext(ctx context.Context, callerSlug, event string, payload map[string]any) []EventResult {
	event = strings.TrimSpace(event)
	if event == "" {
		return []EventResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = withActivePlugin(ctx, callerSlug)

	m.mu.RLock()
	listeners := make([]registeredEventListener, len(m.eventListeners[event]))
	copy(listeners, m.eventListeners[event])
	m.mu.RUnlock()

	results := make([]EventResult, 0, len(listeners))
	for _, l := range listeners {
		if l.fn == nil {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if l.pluginSlug != "" && isPluginActiveInContext(ctx, l.pluginSlug) {
			if m.Logger != nil {
				m.Logger.Warn("skipped re-entrant plugin event listener", "caller", callerSlug, "plugin", l.pluginSlug, "event", event)
			}
			continue
		}
		res, err := l.fn(ctx, cloneEventPayload(payload))
		if err != nil {
			if m.Logger != nil {
				m.Logger.Warn("plugin event listener failed", "event", event, "plugin", l.pluginSlug, "err", err)
			}
			results = append(results, EventResult{
				Plugin: l.pluginSlug,
				OK:     false,
				Error:  err.Error(),
			})
			continue
		}
		if errMsg := extractListenerError(res); errMsg != "" {
			if m.Logger != nil {
				m.Logger.Warn("plugin event listener returned error", "event", event, "plugin", l.pluginSlug, "err", errMsg)
			}
			results = append(results, EventResult{
				Plugin: l.pluginSlug,
				OK:     false,
				Result: res,
				Error:  errMsg,
			})
			continue
		}
		results = append(results, EventResult{
			Plugin: l.pluginSlug,
			OK:     true,
			Result: res,
		})
	}
	return results
}

func cloneEventPayload(payload map[string]any) map[string]any {
	if len(payload) == 0 {
		return map[string]any{}
	}
	raw, err := json.Marshal(payload)
	if err == nil {
		var cloned map[string]any
		if unmarshalErr := json.Unmarshal(raw, &cloned); unmarshalErr == nil && cloned != nil {
			return cloned
		}
	}
	cp := make(map[string]any, len(payload))
	for k, v := range payload {
		cp[k] = v
	}
	return cp
}

func extractListenerError(res any) string {
	resMap, ok := res.(map[string]any)
	if !ok {
		return ""
	}
	if okVal, exists := resMap["ok"]; exists {
		if b, isBool := okVal.(bool); isBool && !b {
			errMsg := strings.TrimSpace(fmt.Sprint(resMap["error"]))
			if errMsg == "" || errMsg == "<nil>" {
				return "event listener returned ok=false"
			}
			return errMsg
		}
	}
	if errVal, exists := resMap["error"]; exists && errVal != nil {
		errMsg := strings.TrimSpace(fmt.Sprint(errVal))
		if errMsg != "" && errMsg != "<nil>" {
			return errMsg
		}
	}
	return ""
}

func (m *Manager) validateExternalURLContext(ctx context.Context, rawURL string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if m != nil && m.urlValidator != nil {
		return m.urlValidator(ctx, rawURL)
	}
	_, err := core.ValidateExternalURLContext(ctx, rawURL)
	return err
}

func (m *Manager) newHTTPClient(timeout time.Duration) *http.Client {
	if m != nil && m.httpClientFactory != nil {
		return m.httpClientFactory(timeout)
	}
	return core.NewSafeHTTPClient(timeout)
}

func (m *Manager) enqueueWebhookFrom(ctx context.Context, pluginSlug, rawURL string, headers map[string]string, body json.RawMessage) (string, error) {
	if m == nil || m.Queue == nil {
		return "", errors.New("queue service is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", errors.New("webhook url is required")
	}
	if err := m.validateExternalURLContext(ctx, rawURL); err != nil {
		return "", err
	}
	if len(body) == 0 {
		body = json.RawMessage("{}")
	}
	hdrs := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		hdrs[k] = v
	}
	if pluginSlug != "" && hdrs["X-TypeDock-Plugin"] == "" {
		hdrs["X-TypeDock-Plugin"] = pluginSlug
	}
	payload := struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
		Body    json.RawMessage   `json:"body,omitempty"`
	}{
		URL:     rawURL,
		Headers: hdrs,
		Body:    body,
	}
	return m.Queue.EnqueueContext(ctx, "webhooks", "webhook:dispatch", payload)
}
