package update

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"golang.org/x/crypto/blake2b"
)

// DefaultPublicKeysCSV holds one or more comma/newline-separated official TypeDock minisign
// public keys (e.g. primary release key + rotation standby key) injected at build time via:
//
//	-ldflags "-X github.com/typedock/typedock/internal/update.DefaultPublicKeysCSV=RW...,RW..."
//
// Supporting multiple keys enables zero-downtime key rotation:
//  1. Release N ships with [OldKey, NewKey] signed by OldKey.
//  2. Release N+1 is signed by NewKey (accepted by all Release N nodes).
//  3. Release N+2 drops OldKey from DefaultPublicKeysCSV.
var DefaultPublicKeysCSV = ""

// MinisignPublicKey represents a parsed minisign Ed25519 public key.
type MinisignPublicKey struct {
	KeyID     [8]byte
	PublicKey ed25519.PublicKey
}

// KeyIDHex returns the 8-byte key ID encoded as uppercase hex.
func (k *MinisignPublicKey) KeyIDHex() string {
	if k == nil {
		return ""
	}
	return strings.ToUpper(hex.EncodeToString(k.KeyID[:]))
}

// SplitPublicKeys splits comma- or newline-separated minisign public keys, preserving
// standard two-line `.pub` blocks (untrusted comment + base64 line).
func SplitPublicKeys(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// If it looks like a single standard two-line .pub file, return as one key.
	lines := nonEmptyLines(raw)
	if len(lines) == 2 && strings.HasPrefix(lines[0], "untrusted comment:") && !strings.Contains(lines[1], ",") {
		return []string{lines[1]}
	}
	var out []string
	for _, line := range lines {
		if strings.HasPrefix(line, "untrusted comment:") {
			continue
		}
		for _, part := range strings.Split(line, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// ResolveTrustedPublicKeys builds the effective minisign keyring from explicit overrides,
// server config/environment variables, and the compiled-in official keyring (DefaultPublicKeysCSV).
// It intentionally NEVER reads keys from the database so a compromised DB/admin UI cannot replace the trust anchor.
func ResolveTrustedPublicKeys(cfg *core.Config, explicit ...string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(raw string) {
		for _, k := range SplitPublicKeys(raw) {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	for _, e := range explicit {
		add(e)
	}
	if cfg != nil {
		add(cfg.UpdatePublicKey)
		for _, k := range cfg.UpdatePublicKeys {
			add(k)
		}
	}
	add(DefaultPublicKeysCSV)
	return out
}

// KeyringIDs returns the parsed uppercase hex KeyIDs for display in admin UI / diagnostics.
func KeyringIDs(pubKeys []string) []string {
	var ids []string
	for _, k := range pubKeys {
		if pk, err := ParseMinisignPublicKey(k); err == nil {
			ids = append(ids, pk.KeyIDHex())
		}
	}
	return ids
}

// ParseMinisignPublicKey parses a minisign public key from either a single base64
// string (e.g. "RW...") or a standard two-line minisign `.pub` file.
func ParseMinisignPublicKey(text string) (*MinisignPublicKey, error) {
	lines := nonEmptyLines(text)
	if len(lines) == 0 {
		return nil, errors.New("empty minisign public key")
	}
	b64 := lines[0]
	if strings.HasPrefix(b64, "untrusted comment:") {
		if len(lines) < 2 {
			return nil, errors.New("minisign public key missing base64 line")
		}
		b64 = lines[1]
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("decode minisign public key: %w", err)
	}
	if len(raw) != 42 {
		return nil, fmt.Errorf("invalid minisign public key length %d (expected 42)", len(raw))
	}
	if raw[0] != 'E' || raw[1] != 'd' {
		return nil, fmt.Errorf("unsupported minisign public key algorithm %q", string(raw[:2]))
	}
	pk := &MinisignPublicKey{
		PublicKey: ed25519.PublicKey(append([]byte(nil), raw[10:42]...)),
	}
	copy(pk.KeyID[:], raw[2:10])
	return pk, nil
}

// VerifyMinisign verifies a standard 4-line `.minisig` signature over data using pubKeyText.
// Supports both legacy ("Ed") and prehashed BLAKE2b-512 ("ED") minisign signatures.
func VerifyMinisign(pubKeyText, sigText string, data []byte) (trustedComment string, err error) {
	pk, err := ParseMinisignPublicKey(pubKeyText)
	if err != nil {
		return "", err
	}
	return verifyMinisignParsed(pk, sigText, data)
}

// VerifyMinisignAny verifies sigText over data against any matching key in pubKeys (keyring).
// Enables zero-downtime key rotation by matching the 8-byte minisign KeyID across all trusted keys.
func VerifyMinisignAny(pubKeys []string, sigText string, data []byte) (matchedKeyID, trustedComment string, err error) {
	if len(pubKeys) == 0 {
		return "", "", errors.New("no trusted minisign public keys configured")
	}
	lines := nonEmptyLines(sigText)
	if len(lines) < 4 {
		return "", "", fmt.Errorf("invalid minisign signature: expected 4 lines, got %d", len(lines))
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil {
		return "", "", fmt.Errorf("decode minisign signature: %w", err)
	}
	if len(sigRaw) != 74 {
		return "", "", fmt.Errorf("invalid minisign signature length %d (expected 74)", len(sigRaw))
	}
	sigKeyID := sigRaw[2:10]

	var matchedKeys []*MinisignPublicKey
	for _, keyText := range pubKeys {
		pk, parseErr := ParseMinisignPublicKey(keyText)
		if parseErr != nil {
			continue
		}
		if bytes.Equal(sigKeyID, pk.KeyID[:]) {
			matchedKeys = append(matchedKeys, pk)
		}
	}
	if len(matchedKeys) == 0 {
		return "", "", fmt.Errorf("minisign key ID %s is not in the trusted keyring", strings.ToUpper(hex.EncodeToString(sigKeyID)))
	}
	var lastErr error
	for _, pk := range matchedKeys {
		tc, vErr := verifyMinisignParsed(pk, sigText, data)
		if vErr == nil {
			return pk.KeyIDHex(), tc, nil
		}
		lastErr = vErr
	}
	return "", "", lastErr
}

func verifyMinisignParsed(pk *MinisignPublicKey, sigText string, data []byte) (trustedComment string, err error) {
	lines := nonEmptyLines(sigText)
	if len(lines) < 4 {
		return "", fmt.Errorf("invalid minisign signature: expected 4 lines, got %d", len(lines))
	}

	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil {
		return "", fmt.Errorf("decode minisign signature: %w", err)
	}
	if len(sigRaw) != 74 {
		return "", fmt.Errorf("invalid minisign signature length %d (expected 74)", len(sigRaw))
	}

	alg := string(sigRaw[:2])
	var prehashed bool
	switch alg {
	case "Ed":
		prehashed = false
	case "ED":
		prehashed = true
	default:
		return "", fmt.Errorf("unsupported minisign signature algorithm %q", alg)
	}

	if !bytes.Equal(sigRaw[2:10], pk.KeyID[:]) {
		return "", errors.New("minisign key ID mismatch")
	}

	sigBytes := sigRaw[10:74]
	msg := data
	if prehashed {
		h := blake2b.Sum512(data)
		msg = h[:]
	}
	if !ed25519.Verify(pk.PublicKey, msg, sigBytes) {
		return "", errors.New("minisign data signature verification failed")
	}

	const tcPrefix = "trusted comment: "
	if !strings.HasPrefix(lines[2], tcPrefix) {
		return "", errors.New("minisign missing trusted comment prefix")
	}
	trustedComment = strings.TrimPrefix(lines[2], tcPrefix)

	globalSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil {
		return "", fmt.Errorf("decode minisign global signature: %w", err)
	}
	if len(globalSig) != ed25519.SignatureSize {
		return "", fmt.Errorf("invalid minisign global signature length %d", len(globalSig))
	}

	globalPayload := make([]byte, 0, len(sigBytes)+len(trustedComment))
	globalPayload = append(globalPayload, sigBytes...)
	globalPayload = append(globalPayload, []byte(trustedComment)...)
	if !ed25519.Verify(pk.PublicKey, globalPayload, globalSig) {
		return "", errors.New("minisign trusted comment global signature verification failed")
	}

	return trustedComment, nil
}

// FormatMinisignPublicKey encodes an Ed25519 public key and 8-byte key ID into minisign format.
func FormatMinisignPublicKey(pub ed25519.PublicKey, keyID [8]byte) string {
	buf := make([]byte, 42)
	buf[0], buf[1] = 'E', 'd'
	copy(buf[2:10], keyID[:])
	copy(buf[10:42], pub)
	return base64.StdEncoding.EncodeToString(buf)
}

// SignMinisign signs data using an Ed25519 private key and returns a standard 4-line `.minisig` string.
func SignMinisign(priv ed25519.PrivateKey, keyID [8]byte, data []byte, prehashed bool, trustedComment string) string {
	msg := data
	alg := [2]byte{'E', 'd'}
	if prehashed {
		alg = [2]byte{'E', 'D'}
		h := blake2b.Sum512(data)
		msg = h[:]
	}
	sig := ed25519.Sign(priv, msg)

	sigLineRaw := make([]byte, 74)
	sigLineRaw[0], sigLineRaw[1] = alg[0], alg[1]
	copy(sigLineRaw[2:10], keyID[:])
	copy(sigLineRaw[10:74], sig)

	globalPayload := make([]byte, 0, len(sig)+len(trustedComment))
	globalPayload = append(globalPayload, sig...)
	globalPayload = append(globalPayload, []byte(trustedComment)...)
	globalSig := ed25519.Sign(priv, globalPayload)

	return fmt.Sprintf(
		"untrusted comment: signature from typedock\n%s\ntrusted comment: %s\n%s\n",
		base64.StdEncoding.EncodeToString(sigLineRaw),
		trustedComment,
		base64.StdEncoding.EncodeToString(globalSig),
	)
}

func nonEmptyLines(s string) []string {
	raw := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var out []string
	for _, l := range raw {
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}
