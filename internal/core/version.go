package core

import (
	"fmt"
	"strconv"
	"strings"
)

// MinCompatibleDBVersion is the oldest TypeDock release that can safely open
// a database migrated by this binary.
const MinCompatibleDBVersion = "0.8.1"

// ParseSemver parses a "vMAJOR.MINOR.PATCH[-prerelease]" string into numeric parts.
func ParseSemver(raw string) (major, minor, patch int, ok bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil || maj < 0 {
		return 0, 0, 0, false
	}
	min, err := strconv.Atoi(parts[1])
	if err != nil || min < 0 {
		return 0, 0, 0, false
	}
	pat := 0
	if len(parts) == 3 {
		pat, err = strconv.Atoi(parts[2])
		if err != nil || pat < 0 {
			return 0, 0, 0, false
		}
	}
	return maj, min, pat, true
}

// CompareSemver compares two semantic version strings (ignoring leading "v" and prerelease suffixes).
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func CompareSemver(a, b string) (int, bool) {
	aMaj, aMin, aPat, okA := ParseSemver(a)
	bMaj, bMin, bPat, okB := ParseSemver(b)
	if !okA || !okB {
		return 0, false
	}
	if aMaj != bMaj {
		if aMaj < bMaj {
			return -1, true
		}
		return 1, true
	}
	if aMin != bMin {
		if aMin < bMin {
			return -1, true
		}
		return 1, true
	}
	if aPat != bPat {
		if aPat < bPat {
			return -1, true
		}
		return 1, true
	}
	return 0, true
}

// NormalizeSemverString trims whitespace and a leading "v" or "V" prefix.
func NormalizeSemverString(v string) string {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	return s
}

// IsExactStableSemver reports whether raw is a strict numeric "MAJOR.MINOR.PATCH" version
// without ranges, wildcards, leading "v", or prerelease/build suffixes.
func IsExactStableSemver(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "vV^~><=*xX+- \t\r\n") {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if len(p) > 1 && p[0] == '0' {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

// IsDevVersion reports whether v is a local development build version (e.g. "0.1.0-dev" or "dev").
func IsDevVersion(v string) bool {
	s := strings.ToLower(strings.TrimSpace(v))
	return s == "" || s == "dev" || strings.HasSuffix(s, "-dev")
}

// SatisfiesMinVersion reports whether current meets requirement (e.g. ">=0.9.0" or "0.9.0").
func SatisfiesMinVersion(current, requirement string) (bool, error) {
	req := strings.TrimSpace(requirement)
	if req == "" {
		return true, nil
	}
	req = strings.TrimSpace(strings.TrimPrefix(req, ">="))
	if _, _, _, ok := ParseSemver(req); !ok {
		return false, fmt.Errorf("invalid version requirement %q", requirement)
	}
	if IsDevVersion(current) {
		return true, nil
	}
	cmp, ok := CompareSemver(current, req)
	if !ok {
		return false, fmt.Errorf("invalid current version %q", current)
	}
	return cmp >= 0, nil
}
