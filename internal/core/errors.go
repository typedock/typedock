package core

import "strings"

// IsDevOrDebug returns true when cfg is configured for local development or debug output.
func IsDevOrDebug(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	if cfg.AppDebug {
		return true
	}
	env := strings.ToLower(strings.TrimSpace(cfg.AppEnv))
	return env == "development" || env == "dev" || env == "local"
}

// PublicError returns detailed error text in development/debug mode, and a safe generic
// fallback message in production so internal paths, SQL errors, or upstream details never leak.
func PublicError(cfg *Config, fallback string, err error) string {
	if err != nil && IsDevOrDebug(cfg) {
		return err.Error()
	}
	if fallback != "" {
		return fallback
	}
	return "internal server error"
}
