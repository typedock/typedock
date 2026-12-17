package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const maxMarkdownFileBytes = 4 << 20 // 4 MiB

var (
	envExactRe  = regexp.MustCompile(`^\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)
	envInlineRe = regexp.MustCompile(`\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// IsSecretKey reports whether a setting key name appears to hold sensitive credentials.
func IsSecretKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	for _, marker := range []string{
		"secret", "token", "password", "passwd",
		"api_key", "apikey", "private_key", "access_key",
		"client_secret", "webhook_secret", "signing_key",
	} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}

// RequireEnvRef requires val to be an exact `${env:VAR_NAME}` reference and resolves it via lookup.
// Plaintext secret literals are rejected so secrets are never committed to state files.
func RequireEnvRef(field, val string, lookup func(string) (string, bool)) (string, error) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", nil
	}
	m := envExactRe.FindStringSubmatch(trimmed)
	if m == nil {
		return "", fmt.Errorf("%s must use ${env:VAR_NAME} reference instead of a plaintext secret", field)
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	envName := m[1]
	resolved, ok := lookup(envName)
	if !ok || strings.TrimSpace(resolved) == "" {
		return "", fmt.Errorf("%s references unset or empty environment variable %q", field, envName)
	}
	return resolved, nil
}

// ResolveEnvString interpolates any `${env:VAR_NAME}` references inside val.
func ResolveEnvString(field, val string, lookup func(string) (string, bool)) (string, bool, error) {
	if !strings.Contains(val, "${env:") {
		return val, false, nil
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	var resolveErr error
	used := false
	out := envInlineRe.ReplaceAllStringFunc(val, func(match string) string {
		if resolveErr != nil {
			return match
		}
		sub := envInlineRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		used = true
		v, ok := lookup(sub[1])
		if !ok {
			resolveErr = fmt.Errorf("%s references unset environment variable %q", field, sub[1])
			return match
		}
		return v
	})
	if resolveErr != nil {
		return "", used, resolveErr
	}
	return out, used, nil
}

// LoadRelativeMarkdown reads a markdown file relative to baseDir, rejecting absolute paths and traversal outside baseDir.
func LoadRelativeMarkdown(baseDir, relPath string) (string, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return "", errors.New("body_markdown_file path is empty")
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("body_markdown_file %q must be a relative path", relPath)
	}
	if strings.TrimSpace(baseDir) == "" {
		baseDir = "."
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base directory: %w", err)
	}
	target := filepath.Clean(filepath.Join(absBase, relPath))
	rel, err := filepath.Rel(absBase, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("body_markdown_file %q escapes state file directory", relPath)
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("read body_markdown_file %q: %w", relPath, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("body_markdown_file %q is a directory", relPath)
	}
	if info.Size() > maxMarkdownFileBytes {
		return "", fmt.Errorf("body_markdown_file %q exceeds %d bytes limit", relPath, maxMarkdownFileBytes)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return "", fmt.Errorf("read body_markdown_file %q: %w", relPath, err)
	}
	return string(data), nil
}
