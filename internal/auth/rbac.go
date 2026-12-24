package auth

import (
	"slices"
	"sort"
	"strings"
)

// Role hierarchy: admin > editor > author > contributor.
var roleHierarchy = []string{"admin", "editor", "author", "contributor"}

// ValidRoles returns the supported TypeDock RBAC roles.
func ValidRoles() []string {
	return []string{"admin", "editor", "author", "contributor"}
}

// IsValidRole checks whether role is a recognized TypeDock role.
func IsValidRole(role string) bool {
	return slices.Contains(roleHierarchy, role)
}

var permissions = map[string][]string{
	// Site settings & audit
	"settings:manage": {"admin"},
	"modules:manage":  {"admin"},
	"users:manage":    {"admin"},
	"themes:manage":   {"admin"},
	"audit:read":      {"admin"},

	// Posts
	"posts:read":       {"admin", "editor", "author", "contributor"},
	"posts:publish":    {"admin", "editor", "author"},
	"posts:create":     {"admin", "editor", "author", "contributor"},
	"posts:edit_any":   {"admin", "editor"},
	"posts:delete_any": {"admin", "editor"},
	"posts:edit_own":   {"admin", "editor", "author", "contributor"},
	"posts:delete_own": {"admin", "editor", "author"},

	// Pages
	"pages:read":       {"admin", "editor", "author", "contributor"},
	"pages:publish":    {"admin", "editor"},
	"pages:create":     {"admin", "editor", "author", "contributor"},
	"pages:edit_any":   {"admin", "editor"},
	"pages:delete_any": {"admin", "editor"},
	"pages:edit_own":   {"admin", "editor", "author", "contributor"},

	// Media
	"media:read":       {"admin", "editor", "author", "contributor"},
	"media:upload":     {"admin", "editor", "author", "contributor"},
	"media:manage_any": {"admin", "editor"},
	"media:manage_own": {"admin", "editor", "author", "contributor"},
	"media:delete_own": {"admin", "editor", "author", "contributor"},

	// Menus, Categories, Tags, Redirects, Slots, Embeds
	"menus:manage":      {"admin", "editor"},
	"categories:manage": {"admin", "editor"},
	"tags:manage":       {"admin", "editor", "author"},
	"redirects:manage":  {"admin", "editor"},
	"slots:manage":      {"admin", "editor"},
	"embeds:manage":     {"admin", "editor"},

	// Content capabilities
	"content:unfiltered_html": {"admin", "editor"},

	// External Sources
	"external_sources:manage": {"admin"},

	// Role shortcuts
	"role:admin":       {"admin"},
	"role:editor":      {"admin", "editor"},
	"role:author":      {"admin", "editor", "author"},
	"role:contributor": {"admin", "editor", "author", "contributor"},
}

// CanModifyPublishedContent reports whether (u, k) may mutate a post/page whose
// current or target status is live ("published" or "scheduled").
func CanModifyPublishedContent(u *User, k *APIKey, postType, currentStatus, nextStatus string) bool {
	isLive := func(s string) bool { return s == "published" || s == "scheduled" }
	if !isLive(currentStatus) && !isLive(nextStatus) {
		return true
	}
	if !CanPublishContent(u, postType) {
		return false
	}
	if k != nil && !k.Allows(postType+"s:publish") {
		return false
	}
	return true
}

// ValidScopes returns all supported API key permission scopes sorted alphabetically
// (excluding internal "role:*" shortcuts).
func ValidScopes() []string {
	out := make([]string, 0, len(permissions))
	for perm := range permissions {
		if strings.HasPrefix(perm, "role:") {
			continue
		}
		out = append(out, perm)
	}
	sort.Strings(out)
	return out
}

// EffectiveScopes returns the sorted list of scopes effectively available to (u, k).
// When k is non-nil, scopes are intersected with the API key's allowed scopes.
func EffectiveScopes(u *User, k *APIKey) []string {
	if u == nil {
		return []string{}
	}
	all := ValidScopes()
	out := make([]string, 0, len(all))
	for _, sc := range all {
		if !Can(u, sc) {
			continue
		}
		if k != nil && !k.Allows(sc) {
			continue
		}
		out = append(out, sc)
	}
	return out
}

// IsValidScope reports whether scope is a supported API key permission scope (or "*").
func IsValidScope(scope string) bool {
	if scope == "*" {
		return true
	}
	if strings.HasPrefix(scope, "role:") {
		return false
	}
	_, ok := permissions[scope]
	return ok
}

// Can checks if the user has the given permission.
func Can(u *User, perm string) bool {
	if u == nil {
		return false
	}
	allowed, ok := permissions[perm]
	if !ok {
		return false
	}
	role := u.Role
	if role == "" {
		role = "contributor"
	}
	return slices.Contains(allowed, role)
}

// HasRole checks if the user's role is at or above minimumRole in hierarchy.
func HasRole(u *User, minimumRole string) bool {
	if u == nil {
		return false
	}
	userIdx := slices.Index(roleHierarchy, u.Role)
	targetIdx := slices.Index(roleHierarchy, minimumRole)
	if userIdx < 0 || targetIdx < 0 {
		return false
	}
	return userIdx <= targetIdx
}

// CanEditContent enforces ownership checks for posts and pages.
func CanEditContent(u *User, postType, authorID string) bool {
	if u == nil {
		return false
	}
	prefix := "posts"
	if postType == "page" {
		prefix = "pages"
	}
	if Can(u, prefix+":edit_any") {
		return true
	}
	return Can(u, prefix+":edit_own") && authorID != "" && authorID == u.ID
}

// CanDeleteContent enforces deletion ownership checks for posts and pages.
func CanDeleteContent(u *User, postType, authorID string) bool {
	if u == nil {
		return false
	}
	prefix := "posts"
	if postType == "page" {
		prefix = "pages"
	}
	if Can(u, prefix+":delete_any") {
		return true
	}
	if postType == "page" {
		return false
	}
	return Can(u, "posts:delete_own") && authorID != "" && authorID == u.ID
}

// CanPublishContent checks whether the user can publish a post or page.
func CanPublishContent(u *User, postType string) bool {
	if u == nil {
		return false
	}
	if postType == "page" {
		return Can(u, "pages:publish")
	}
	return Can(u, "posts:publish")
}
