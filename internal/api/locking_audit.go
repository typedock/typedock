package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/audit"
	"github.com/typedock/typedock/internal/auth"
)

func formatPostETag(version int) string {
	if version <= 0 {
		version = 1
	}
	return fmt.Sprintf(`"v%d"`, version)
}

// expectedVersionFromIfMatch validates If-Match against currentVersion and returns the
// expected version to enforce atomically in SQL (0 means no version lock, e.g. empty or "*").
func expectedVersionFromIfMatch(header string, currentVersion int) (int, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, true
	}
	if currentVersion <= 0 {
		currentVersion = 1
	}
	wantQuoted := formatPostETag(currentVersion)
	wantPlain := fmt.Sprintf("v%d", currentVersion)
	wantNum := strconv.Itoa(currentVersion)
	for _, part := range strings.Split(header, ",") {
		tok := strings.TrimSpace(part)
		if tok == "*" {
			return 0, true
		}
		tok = strings.TrimPrefix(tok, "W/")
		tok = strings.TrimPrefix(tok, "w/")
		if tok == wantQuoted || strings.Trim(tok, `"`) == wantPlain || strings.Trim(tok, `"`) == wantNum {
			return currentVersion, true
		}
	}
	return 0, false
}

func isValidateOnly(r *http.Request) bool {
	if r == nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("validate_only")))
	return v == "1" || v == "true"
}

func writePreconditionFailed(w http.ResponseWriter, currentVersion int) {
	if currentVersion <= 0 {
		currentVersion = 1
	}
	etag := formatPostETag(currentVersion)
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusPreconditionFailed, map[string]any{
		"error":           "resource version mismatch (If-Match precondition failed)",
		"code":            "resource.precondition_failed",
		"field":           "If-Match",
		"hint":            "Reload the resource to obtain its latest version/ETag and retry.",
		"retryable":       false,
		"current_version": currentVersion,
		"current_etag":    etag,
	})
}

func (h *Handler) recordAudit(u *auth.User, k *auth.APIKey, targetType, targetID, action string, changes map[string]any) {
	if h == nil || h.Audit == nil {
		return
	}
	payload := map[string]any{}
	for mk, mv := range changes {
		payload[mk] = mv
	}
	actorID := ""
	actorName := ""
	if u != nil {
		actorID = u.ID
		actorName = strings.TrimSpace(u.DisplayName)
		if actorName == "" {
			actorName = strings.TrimSpace(u.Name)
		}
		// Never fall back to u.Email so audit logs do not expose user email addresses to API key holders.
		if actorName == "" {
			actorName = u.ID
		}
	}
	if k != nil {
		payload["api_key_id"] = k.ID
		payload["api_key_prefix"] = k.KeyPrefix
	}
	if err := h.Audit.Record(targetType, targetID, action, payload, actorID, actorName); err != nil {
		if h.Logger != nil {
			h.Logger.Warn("failed to record audit log", "target_type", targetType, "target_id", targetID, "action", action, "err", err)
		} else {
			slog.Warn("failed to record audit log", "target_type", targetType, "target_id", targetID, "action", action, "err", err)
		}
	}
}

func (h *Handler) registerAuditRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/audit", h.withAPIKey("audit:read", h.handleAuditList))
}

func parseAuditPagination(r *http.Request) (page, perPage int) {
	page = 1
	perPage = 50
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			page = n
		}
	}
	rawPer := strings.TrimSpace(r.URL.Query().Get("per_page"))
	if rawPer == "" {
		rawPer = strings.TrimSpace(r.URL.Query().Get("limit"))
	}
	if rawPer != "" {
		if n, err := strconv.Atoi(rawPer); err == nil && n > 0 {
			perPage = n
		}
	}
	if perPage > 100 {
		perPage = 100
	}
	return page, perPage
}

func (h *Handler) handleAuditList(w http.ResponseWriter, r *http.Request, u *auth.User, k *auth.APIKey) {
	if h.Audit == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []*audit.Entry{},
			"meta": map[string]any{"total": 0, "page": 1, "per_page": 50},
		})
		return
	}
	page, perPage := parseAuditPagination(r)
	entries, total, err := h.Audit.List(audit.Filter{
		TargetType: r.URL.Query().Get("target_type"),
		TargetID:   r.URL.Query().Get("target_id"),
		Action:     r.URL.Query().Get("action"),
		UserID:     r.URL.Query().Get("user_id"),
		Limit:      perPage,
		Offset:     (page - 1) * perPage,
	})
	if err != nil {
		h.writeInternalError(w, http.StatusInternalServerError, "failed to load audit log", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": entries,
		"meta": map[string]any{
			"total":    total,
			"page":     page,
			"per_page": perPage,
		},
	})
}
