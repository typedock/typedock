package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

func (h *Handler) registerQueueRoutes(
	mux *http.ServeMux,
	authed func(http.HandlerFunc) http.Handler,
	_ func(string, http.HandlerFunc) http.Handler,
) {
	mux.Handle("POST /admin/api/queue/tick", authed(h.handleAPIQueueTick))
}

func (h *Handler) handleAPIQueueTick(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.Queue == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "queue service unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := h.Queue.Tick(ctx, 10)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                  true,
		"processed":           res.Processed,
		"succeeded":           res.Succeeded,
		"failed":              res.Failed,
		"published_scheduled": res.PublishedScheduled,
	})
}
