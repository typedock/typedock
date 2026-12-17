package external

import (
	"crypto/subtle"
	"strings"
)

// CredentialsEqual reports whether the decrypted stored credentials for sourceID match want
// without returning secret values to the caller.
func (s *Service) CredentialsEqual(sourceID string, want map[string]string) (bool, error) {
	stored, err := s.loadCredentials(sourceID)
	if err != nil {
		return false, err
	}
	cleanWant := filterNonEmptyStrings(want)
	if len(stored) != len(cleanWant) {
		return false, nil
	}
	for k, wv := range cleanWant {
		sv, ok := stored[k]
		if !ok {
			return false, nil
		}
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(sv)), []byte(strings.TrimSpace(wv))) != 1 {
			return false, nil
		}
	}
	return true, nil
}
