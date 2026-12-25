package api

import (
	"net/http"
	"strings"
)

// Canonical REST API v1 error codes.
const (
	ErrCodeBadRequest         = "request.bad_request"
	ErrCodeInvalidJSON        = "request.invalid_json"
	ErrCodeUnauthorized       = "auth.unauthorized"
	ErrCodeForbidden          = "auth.forbidden"
	ErrCodeNotFound           = "resource.not_found"
	ErrCodeConflict           = "resource.conflict"
	ErrCodePreconditionFailed = "resource.precondition_failed"
	ErrCodeValidationFailed   = "validation.failed"
	ErrCodeValidationRequired = "validation.required"
	ErrCodeInvalidTimestamp   = "validation.invalid_timestamp"
	ErrCodeInvalidStatus      = "validation.invalid_status"
	ErrCodePageParentNotFound = "page.parent_not_found"
	ErrCodeParentNotFound     = "resource.parent_not_found"
	ErrCodeInvalidParent      = "resource.invalid_parent"
	ErrCodeCategoryNotFound   = "taxonomy.category_not_found"
	ErrCodeTagNotFound        = "taxonomy.tag_not_found"
	ErrCodeExternalIDConflict = "content.external_id_conflict"
	ErrCodeRateLimitExceeded  = "rate_limit.exceeded"
	ErrCodeUpstreamError      = "upstream.error"
	ErrCodeInternalError      = "internal.error"
	ErrCodeAPIError           = "api.error"
)

// KnownErrorCodes returns the full list of canonical REST API v1 error codes.
func KnownErrorCodes() []string {
	return []string{
		ErrCodeBadRequest,
		ErrCodeInvalidJSON,
		ErrCodeUnauthorized,
		ErrCodeForbidden,
		ErrCodeNotFound,
		ErrCodeConflict,
		ErrCodePreconditionFailed,
		ErrCodeValidationFailed,
		ErrCodeValidationRequired,
		ErrCodeInvalidTimestamp,
		ErrCodeInvalidStatus,
		ErrCodePageParentNotFound,
		ErrCodeParentNotFound,
		ErrCodeInvalidParent,
		ErrCodeCategoryNotFound,
		ErrCodeTagNotFound,
		ErrCodeExternalIDConflict,
		ErrCodeRateLimitExceeded,
		ErrCodeUpstreamError,
		ErrCodeInternalError,
		ErrCodeAPIError,
	}
}

// APIError is TypeDock's structured machine-readable error envelope.
// The top-level "error" string is preserved for backward compatibility.
type APIError struct {
	Error         string `json:"error"`
	Code          string `json:"code"`
	Field         string `json:"field,omitempty"`
	ExistingID    string `json:"existing_id,omitempty"`
	Hint          string `json:"hint,omitempty"`
	RequiredScope string `json:"required_scope,omitempty"`
	Retryable     bool   `json:"retryable"`
}

func writeTypedError(w http.ResponseWriter, status int, ae APIError) {
	if ae.Code == "" {
		ae.Code = defaultErrorCode(status)
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		ae.Retryable = true
	}
	writeJSON(w, status, ae)
}

func writeForbiddenScope(w http.ResponseWriter, msg, requiredScope string) {
	ae := APIError{
		Error:         msg,
		Code:          ErrCodeForbidden,
		RequiredScope: requiredScope,
	}
	if requiredScope != "" {
		ae.Hint = "Use an API key granted scope " + requiredScope + "."
	} else {
		ae.Hint = "Use an API key with the required permission scope."
	}
	writeTypedError(w, http.StatusForbidden, ae)
}

func classifyAPIError(status int, msg string) APIError {
	lower := strings.ToLower(strings.TrimSpace(msg))
	ae := APIError{
		Error:     msg,
		Code:      defaultErrorCode(status),
		Retryable: status == http.StatusTooManyRequests || status >= 500,
	}

	switch {
	case strings.HasPrefix(lower, "parent_slug not found"):
		ae.Code = "page.parent_not_found"
		ae.Field = "parent_slug"
		ae.Hint = "Create the parent page first, or omit parent_slug."
	case strings.HasPrefix(lower, "parent_id not found"):
		ae.Code = "resource.parent_not_found"
		ae.Field = "parent_id"
		ae.Hint = "Create the parent resource first, or omit parent_id."
	case strings.Contains(lower, "cannot be its own parent"):
		ae.Code = "resource.invalid_parent"
		ae.Field = "parent_id"
		ae.Hint = "Choose a different parent or pass an empty string to detach."
	case strings.HasPrefix(lower, "category_id not found"):
		ae.Code = "taxonomy.category_not_found"
		ae.Field = "category_ids"
		ae.Hint = "Create the category first or pass valid category IDs."
	case strings.HasPrefix(lower, "tag_id not found"):
		ae.Code = "taxonomy.tag_not_found"
		ae.Field = "tag_ids"
		ae.Hint = "Create the tag first or pass valid tag IDs."
	case strings.HasPrefix(lower, "invalid published_at"):
		ae.Code = "validation.invalid_timestamp"
		ae.Field = "published_at"
		ae.Hint = "Use RFC3339 (e.g. 2026-01-15T09:00:00Z) or YYYY-MM-DD HH:MM:SS."
	case strings.HasPrefix(lower, "invalid scheduled_at"):
		ae.Code = "validation.invalid_timestamp"
		ae.Field = "scheduled_at"
		ae.Hint = "Use RFC3339 (e.g. 2026-01-15T09:00:00Z) or YYYY-MM-DD HH:MM:SS."
	case strings.HasPrefix(lower, "invalid status"):
		ae.Code = "validation.invalid_status"
		ae.Field = "status"
		ae.Hint = "Use one of: draft, published, scheduled, trash."
	case strings.HasPrefix(lower, "title is required"):
		ae.Code = "validation.required"
		ae.Field = "title"
		ae.Hint = "Provide a non-empty title string."
	case strings.HasPrefix(lower, "name is required") || strings.HasPrefix(lower, "name cannot be empty"):
		ae.Code = "validation.required"
		ae.Field = "name"
		ae.Hint = "Provide a non-empty name string."
	case strings.HasPrefix(lower, "source_url is required"):
		ae.Code = "validation.required"
		ae.Field = "source_url"
		ae.Hint = "Provide an http(s) source_url to import."
	case strings.Contains(lower, "external_id already belongs"):
		ae.Code = "content.external_id_conflict"
		ae.Field = "external_id"
		ae.Hint = "Use a distinct external_id or target the matching post/page endpoint."
	case strings.Contains(lower, "invalid json"):
		ae.Code = "request.invalid_json"
		ae.Hint = "Send a valid UTF-8 JSON object matching the endpoint schema."
	case status == http.StatusUnauthorized:
		ae.Code = "auth.unauthorized"
		ae.Hint = "Provide a valid Authorization: Bearer td_... API key header."
	case status == http.StatusForbidden:
		ae.Code = "auth.forbidden"
		ae.Hint = "Use an API key with the required permission scope."
	case status == http.StatusNotFound:
		ae.Code = "resource.not_found"
	case status == http.StatusConflict:
		ae.Code = "resource.conflict"
	case status == http.StatusPreconditionFailed:
		ae.Code = "resource.precondition_failed"
		ae.Hint = "Reload the resource to obtain its latest version/ETag and retry."
	case status == http.StatusTooManyRequests:
		ae.Code = "rate_limit.exceeded"
		ae.Hint = "Back off and retry the request after a short delay."
		ae.Retryable = true
	}
	return ae
}

func defaultErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "request.bad_request"
	case http.StatusUnauthorized:
		return "auth.unauthorized"
	case http.StatusForbidden:
		return "auth.forbidden"
	case http.StatusNotFound:
		return "resource.not_found"
	case http.StatusConflict:
		return "resource.conflict"
	case http.StatusPreconditionFailed:
		return "resource.precondition_failed"
	case http.StatusUnprocessableEntity:
		return "validation.failed"
	case http.StatusTooManyRequests:
		return "rate_limit.exceeded"
	case http.StatusBadGateway:
		return "upstream.error"
	default:
		if status >= 500 {
			return "internal.error"
		}
		return "api.error"
	}
}
