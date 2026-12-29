package update

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/core"
)

const (
	// HybridAlgorithm identifies TypeDock's dual-signature scheme combining classical
	// Ed25519 with post-quantum NIST FIPS 204 ML-DSA-65. Both signatures must verify.
	HybridAlgorithm = "ed25519+mldsa65"

	// ReleaseSignatureContext provides domain separation for release artifact signatures
	// (passed natively as the FIPS 204 ML-DSA context and bound inside the canonical transcript).
	ReleaseSignatureContext = "typedock-release-v1"

	// RegistryCatalogSignatureContext provides domain separation for signed plugin registry
	// catalog v2 signatures so release signatures and registry signatures are never interchangeable.
	RegistryCatalogSignatureContext = "typedock-registry-catalog-v2"

	// PublicKeyPrefix identifies a compact TypeDock v1 hybrid public key string:
	//   tdpk1:<16-hex-key-id>:<base64(ed25519Pub || mldsa65Pub)>
	PublicKeyPrefix = "tdpk1"

	// SecretKeyPrefix identifies a compact TypeDock v1 hybrid secret seed string:
	//   tdsk1:<16-hex-key-id>:<base64(ed25519Seed(32B) || mldsa65Seed(32B))>
	SecretKeyPrefix = "tdsk1"

	hybridKeyIDDomain   = "typedock-pk-v1\x00"
	hybridSigTranscript = "typedock-hybrid-sig-v1"
)

//go:embed release_keyring.json
var embeddedReleaseKeyringJSON []byte

// DefaultPublicKeysCSV holds optional comma/newline-separated hybrid public keys
// injected at build time via:
//
//	-ldflags "-X github.com/typedock/typedock/internal/update.DefaultPublicKeysCSV=tdpk1:...,tdpk1:..."
//
// Official builds embed their trusted public keyring in release_keyring.json;
// DefaultPublicKeysCSV allows custom distributions to inject additional keys at build time.
var DefaultPublicKeysCSV = ""

// ReleaseKeyring mirrors release_keyring.json embedded in the binary.
type ReleaseKeyring struct {
	Version   int               `json:"version"`
	Algorithm string            `json:"algorithm"`
	Keys      []ReleaseKeyEntry `json:"keys"`
}

// ReleaseKeyEntry describes a single trusted public key in release_keyring.json.
type ReleaseKeyEntry struct {
	ID        string `json:"id"`
	Label     string `json:"label,omitempty"`
	PublicKey string `json:"public_key"`
}

// HybridPublicKey holds a verified Ed25519 + ML-DSA-65 public key pair and its KeyID.
type HybridPublicKey struct {
	KeyID   string
	Ed25519 ed25519.PublicKey
	MLDSA65 *mldsa.PublicKey
}

// HybridPrivateKey holds an Ed25519 + ML-DSA-65 signing key pair derived from two 32-byte seeds.
type HybridPrivateKey struct {
	KeyID     string
	Ed25519   ed25519.PrivateKey
	MLDSA65   *mldsa.PrivateKey
	edSeed    []byte
	mldsaSeed []byte
}

// HybridSignature is the detached JSON signature envelope written to checksums.txt.sig.
// All metadata fields (Version, Algorithm, Context, KeyID, ReleaseVersion, SignedAt, Comment)
// are cryptographically bound into both the Ed25519 and ML-DSA-65 signatures alongside the
// SHA-512 digest and byte length of the signed payload.
type HybridSignature struct {
	Version        int    `json:"version"`
	Algorithm      string `json:"algorithm"`
	Context        string `json:"context"`
	KeyID          string `json:"key_id"`
	ReleaseVersion string `json:"release_version"`
	SignedAt       string `json:"signed_at,omitempty"`
	Comment        string `json:"comment,omitempty"`
	Ed25519        string `json:"ed25519"`
	MLDSA65        string `json:"mldsa65"`
}

// NormalizeReleaseVersion trims whitespace and a leading "v" prefix so "v0.5.0" and "0.5.0" compare identically.
func NormalizeReleaseVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	return v
}

func computeHybridKeyID(edPub ed25519.PublicKey, mlPub *mldsa.PublicKey) string {
	mlBytes := mlPub.Bytes()
	buf := make([]byte, 0, len(hybridKeyIDDomain)+len(edPub)+len(mlBytes))
	buf = append(buf, hybridKeyIDDomain...)
	buf = append(buf, edPub...)
	buf = append(buf, mlBytes...)
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8])
}

func appendLengthPrefixedBytes(dst, field []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(field)))
	dst = append(dst, lenBuf[:]...)
	return append(dst, field...)
}

func appendLengthPrefixedString(dst []byte, s string) []byte {
	return appendLengthPrefixedBytes(dst, []byte(s))
}

// hybridSigningPayload builds an unambiguous, length-prefixed canonical transcript binding
// every envelope field (version, algorithm, context, key_id, release_version, signed_at, comment)
// together with the SHA-512 digest and exact byte length of data.
func hybridSigningPayload(env *HybridSignature, data []byte) []byte {
	digest := sha512.Sum512(data)
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(len(data)))

	buf := make([]byte, 0, 256)
	buf = appendLengthPrefixedString(buf, hybridSigTranscript)
	buf = appendLengthPrefixedString(buf, strconv.Itoa(env.Version))
	buf = appendLengthPrefixedString(buf, env.Algorithm)
	buf = appendLengthPrefixedString(buf, env.Context)
	buf = appendLengthPrefixedString(buf, env.KeyID)
	buf = appendLengthPrefixedString(buf, env.ReleaseVersion)
	buf = appendLengthPrefixedString(buf, env.SignedAt)
	buf = appendLengthPrefixedString(buf, env.Comment)
	buf = appendLengthPrefixedBytes(buf, digest[:])
	buf = appendLengthPrefixedBytes(buf, sizeBuf[:])
	return buf
}

// GenerateHybridKeyPair creates a fresh Ed25519 + ML-DSA-65 signing key pair.
func GenerateHybridKeyPair() (*HybridPrivateKey, *HybridPublicKey, error) {
	edSeed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(edSeed); err != nil {
		return nil, nil, fmt.Errorf("generate ed25519 seed: %w", err)
	}
	mlSeed := make([]byte, mldsa.PrivateKeySize)
	if _, err := rand.Read(mlSeed); err != nil {
		return nil, nil, fmt.Errorf("generate mldsa65 seed: %w", err)
	}
	return hybridKeysFromSeeds(edSeed, mlSeed)
}

func hybridKeysFromSeeds(edSeed, mlSeed []byte) (*HybridPrivateKey, *HybridPublicKey, error) {
	if len(edSeed) != ed25519.SeedSize {
		return nil, nil, fmt.Errorf("invalid ed25519 seed length %d", len(edSeed))
	}
	if len(mlSeed) != mldsa.PrivateKeySize {
		return nil, nil, fmt.Errorf("invalid mldsa65 seed length %d", len(mlSeed))
	}
	edPriv := ed25519.NewKeyFromSeed(edSeed)
	edPub, ok := edPriv.Public().(ed25519.PublicKey)
	if !ok {
		return nil, nil, errors.New("derive ed25519 public key failed")
	}
	mlPriv, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), mlSeed)
	if err != nil {
		return nil, nil, fmt.Errorf("derive mldsa65 private key: %w", err)
	}
	mlPub := mlPriv.PublicKey()
	keyID := computeHybridKeyID(edPub, mlPub)

	edSeedCopy := append([]byte(nil), edSeed...)
	mlSeedCopy := append([]byte(nil), mlSeed...)
	priv := &HybridPrivateKey{
		KeyID:     keyID,
		Ed25519:   edPriv,
		MLDSA65:   mlPriv,
		edSeed:    edSeedCopy,
		mldsaSeed: mlSeedCopy,
	}
	pub := &HybridPublicKey{
		KeyID:   keyID,
		Ed25519: edPub,
		MLDSA65: mlPub,
	}
	return priv, pub, nil
}

// PublicKey returns the public half of sk.
func (sk *HybridPrivateKey) PublicKey() *HybridPublicKey {
	if sk == nil || sk.MLDSA65 == nil {
		return nil
	}
	edPub, ok := sk.Ed25519.Public().(ed25519.PublicKey)
	if !ok {
		return nil
	}
	return &HybridPublicKey{
		KeyID:   sk.KeyID,
		Ed25519: edPub,
		MLDSA65: sk.MLDSA65.PublicKey(),
	}
}

// FormatSecretKey encodes the compact 64-byte hybrid seed (Ed25519 + ML-DSA-65) as:
//
//	tdsk1:<key_id>:<base64>
func (sk *HybridPrivateKey) FormatSecretKey() string {
	raw := make([]byte, 0, ed25519.SeedSize+mldsa.PrivateKeySize)
	raw = append(raw, sk.edSeed...)
	raw = append(raw, sk.mldsaSeed...)
	return fmt.Sprintf("%s:%s:%s", SecretKeyPrefix, sk.KeyID, base64.RawStdEncoding.EncodeToString(raw))
}

// FormatPublicKey encodes the hybrid public key (Ed25519 + ML-DSA-65) as:
//
//	tdpk1:<key_id>:<base64>
func (pk *HybridPublicKey) FormatPublicKey() string {
	mlBytes := pk.MLDSA65.Bytes()
	raw := make([]byte, 0, len(pk.Ed25519)+len(mlBytes))
	raw = append(raw, pk.Ed25519...)
	raw = append(raw, mlBytes...)
	return fmt.Sprintf("%s:%s:%s", PublicKeyPrefix, pk.KeyID, base64.RawStdEncoding.EncodeToString(raw))
}

// ParseHybridPrivateKey decodes a `tdsk1:<key_id>:<base64>` secret key string.
func ParseHybridPrivateKey(text string) (*HybridPrivateKey, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("empty hybrid secret key")
	}
	parts := strings.Split(text, ":")
	if len(parts) != 3 || parts[0] != SecretKeyPrefix {
		return nil, fmt.Errorf("invalid hybrid secret key format (expected %s:<key_id>:<base64>)", SecretKeyPrefix)
	}
	declaredID := strings.ToLower(strings.TrimSpace(parts[1]))
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(parts[2]))
	if err != nil {
		// Accept padded base64 as fallback.
		raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(parts[2]))
		if err != nil {
			return nil, fmt.Errorf("decode hybrid secret key: %w", err)
		}
	}
	expectedLen := ed25519.SeedSize + mldsa.PrivateKeySize
	if len(raw) != expectedLen {
		return nil, fmt.Errorf("invalid hybrid secret key length %d (expected %d)", len(raw), expectedLen)
	}
	priv, _, err := hybridKeysFromSeeds(raw[:ed25519.SeedSize], raw[ed25519.SeedSize:])
	if err != nil {
		return nil, err
	}
	if priv.KeyID != declaredID {
		return nil, fmt.Errorf("hybrid secret key ID mismatch: declared %q, derived %q", declaredID, priv.KeyID)
	}
	return priv, nil
}

// ParseHybridPublicKey decodes a `tdpk1:<key_id>:<base64>` public key string.
func ParseHybridPublicKey(text string) (*HybridPublicKey, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("empty hybrid public key")
	}
	parts := strings.Split(text, ":")
	if len(parts) != 3 || parts[0] != PublicKeyPrefix {
		return nil, fmt.Errorf("invalid hybrid public key format (expected %s:<key_id>:<base64>)", PublicKeyPrefix)
	}
	declaredID := strings.ToLower(strings.TrimSpace(parts[1]))
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(parts[2]))
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(parts[2]))
		if err != nil {
			return nil, fmt.Errorf("decode hybrid public key: %w", err)
		}
	}
	if len(raw) <= ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid hybrid public key length %d", len(raw))
	}
	edPub := ed25519.PublicKey(append([]byte(nil), raw[:ed25519.PublicKeySize]...))
	mlPub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), raw[ed25519.PublicKeySize:])
	if err != nil {
		return nil, fmt.Errorf("parse mldsa65 public key: %w", err)
	}
	derivedID := computeHybridKeyID(edPub, mlPub)
	if derivedID != declaredID {
		return nil, fmt.Errorf("hybrid public key ID mismatch: declared %q, derived %q", declaredID, derivedID)
	}
	return &HybridPublicKey{
		KeyID:   derivedID,
		Ed25519: edPub,
		MLDSA65: mlPub,
	}, nil
}

// SignHybrid signs data together with releaseVersion, timestamp, and comment using both
// Ed25519 and ML-DSA-65 (FIPS 204) under ReleaseSignatureContext and returns a formatted
// JSON HybridSignature envelope.
func SignHybrid(priv *HybridPrivateKey, data []byte, releaseVersion, comment string) (string, error) {
	return SignHybridWithContext(priv, ReleaseSignatureContext, data, releaseVersion, comment)
}

// SignHybridWithContext signs data using both Ed25519 and ML-DSA-65 (FIPS 204) under an explicit
// domain separation context (e.g. ReleaseSignatureContext or RegistryCatalogSignatureContext).
func SignHybridWithContext(priv *HybridPrivateKey, sigContext string, data []byte, releaseVersion, comment string) (string, error) {
	if priv == nil || len(priv.Ed25519) != ed25519.PrivateKeySize || priv.MLDSA65 == nil {
		return "", errors.New("invalid hybrid private key")
	}
	sigContext = strings.TrimSpace(sigContext)
	if sigContext == "" {
		return "", errors.New("signature context is required")
	}
	releaseVersion = strings.TrimSpace(releaseVersion)
	if releaseVersion == "" {
		return "", errors.New("release version is required for hybrid signature")
	}
	env := HybridSignature{
		Version:        1,
		Algorithm:      HybridAlgorithm,
		Context:        sigContext,
		KeyID:          priv.KeyID,
		ReleaseVersion: releaseVersion,
		SignedAt:       time.Now().UTC().Format(time.RFC3339),
		Comment:        strings.TrimSpace(comment),
	}
	transcript := hybridSigningPayload(&env, data)
	edSig := ed25519.Sign(priv.Ed25519, transcript)
	mlSig, err := priv.MLDSA65.Sign(rand.Reader, transcript, &mldsa.Options{
		Context: sigContext,
	})
	if err != nil {
		return "", fmt.Errorf("sign with mldsa65: %w", err)
	}
	env.Ed25519 = base64.StdEncoding.EncodeToString(edSig)
	env.MLDSA65 = base64.StdEncoding.EncodeToString(mlSig)
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal hybrid signature: %w", err)
	}
	return string(b) + "\n", nil
}

func parseHybridSignatureEnvelope(sigText, expectedContext string) (*HybridSignature, []byte, []byte, error) {
	sigText = strings.TrimSpace(sigText)
	if sigText == "" {
		return nil, nil, nil, errors.New("empty signature")
	}
	expectedContext = strings.TrimSpace(expectedContext)
	if expectedContext == "" {
		return nil, nil, nil, errors.New("expected signature context is required")
	}
	var env HybridSignature
	if err := json.Unmarshal([]byte(sigText), &env); err != nil {
		return nil, nil, nil, fmt.Errorf("parse hybrid signature JSON: %w", err)
	}
	if env.Version != 1 {
		return nil, nil, nil, fmt.Errorf("unsupported hybrid signature version %d", env.Version)
	}
	if env.Algorithm != HybridAlgorithm {
		return nil, nil, nil, fmt.Errorf("unsupported signature algorithm %q (expected %q)", env.Algorithm, HybridAlgorithm)
	}
	if env.Context != expectedContext {
		return nil, nil, nil, fmt.Errorf("invalid signature context %q (expected %q)", env.Context, expectedContext)
	}
	env.KeyID = strings.ToLower(strings.TrimSpace(env.KeyID))
	if env.KeyID == "" {
		return nil, nil, nil, errors.New("hybrid signature missing key_id")
	}
	if strings.TrimSpace(env.ReleaseVersion) == "" {
		return nil, nil, nil, errors.New("hybrid signature missing release_version")
	}
	edSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(env.Ed25519))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("decode ed25519 signature: %w", err)
	}
	if len(edSig) != ed25519.SignatureSize {
		return nil, nil, nil, fmt.Errorf("invalid ed25519 signature length %d", len(edSig))
	}
	mlSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(env.MLDSA65))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("decode mldsa65 signature: %w", err)
	}
	if len(mlSig) == 0 {
		return nil, nil, nil, errors.New("empty mldsa65 signature")
	}
	return &env, edSig, mlSig, nil
}

func verifyHybridParsed(pk *HybridPublicKey, env *HybridSignature, expectedContext string, edSig, mlSig, data []byte) error {
	if pk == nil || pk.MLDSA65 == nil || len(pk.Ed25519) != ed25519.PublicKeySize {
		return errors.New("invalid hybrid public key")
	}
	if pk.KeyID != env.KeyID {
		return fmt.Errorf("hybrid signature key_id %q does not match public key %q", env.KeyID, pk.KeyID)
	}
	transcript := hybridSigningPayload(env, data)
	if !ed25519.Verify(pk.Ed25519, transcript, edSig) {
		return errors.New("ed25519 signature verification failed")
	}
	if err := mldsa.Verify(pk.MLDSA65, transcript, mlSig, &mldsa.Options{
		Context: expectedContext,
	}); err != nil {
		return fmt.Errorf("mldsa65 signature verification failed: %w", err)
	}
	return nil
}

// VerifyHybrid verifies a detached HybridSignature envelope against a single `tdpk1:...` public key
// under ReleaseSignatureContext.
func VerifyHybrid(pubKeyText, sigText string, data []byte) (*HybridSignature, error) {
	return VerifyHybridWithContext(pubKeyText, ReleaseSignatureContext, sigText, data)
}

// VerifyHybridWithContext verifies a detached HybridSignature envelope against a single `tdpk1:...`
// public key under an explicit domain separation context.
func VerifyHybridWithContext(pubKeyText, expectedContext, sigText string, data []byte) (*HybridSignature, error) {
	pk, err := ParseHybridPublicKey(pubKeyText)
	if err != nil {
		return nil, err
	}
	env, edSig, mlSig, err := parseHybridSignatureEnvelope(sigText, expectedContext)
	if err != nil {
		return nil, err
	}
	if err := verifyHybridParsed(pk, env, expectedContext, edSig, mlSig, data); err != nil {
		return nil, err
	}
	return env, nil
}

// VerifyHybridAny verifies sigText over data against any matching key in pubKeys (keyring)
// under ReleaseSignatureContext.
func VerifyHybridAny(pubKeys []string, sigText string, data []byte) (matchedKeyID string, sig *HybridSignature, err error) {
	return VerifyHybridAnyWithContext(pubKeys, ReleaseSignatureContext, sigText, data)
}

// VerifyHybridAnyWithContext verifies sigText over data against any matching key in pubKeys (keyring)
// under an explicit domain separation context.
func VerifyHybridAnyWithContext(pubKeys []string, expectedContext, sigText string, data []byte) (matchedKeyID string, sig *HybridSignature, err error) {
	if len(pubKeys) == 0 {
		return "", nil, errors.New("no trusted public keys configured")
	}
	env, edSig, mlSig, err := parseHybridSignatureEnvelope(sigText, expectedContext)
	if err != nil {
		return "", nil, err
	}
	var matched []*HybridPublicKey
	for _, keyText := range pubKeys {
		pk, parseErr := ParseHybridPublicKey(keyText)
		if parseErr != nil {
			continue
		}
		if pk.KeyID == env.KeyID {
			matched = append(matched, pk)
		}
	}
	if len(matched) == 0 {
		return "", nil, fmt.Errorf("signature key_id %s is not in the trusted keyring", env.KeyID)
	}
	var lastErr error
	for _, pk := range matched {
		if vErr := verifyHybridParsed(pk, env, expectedContext, edSig, mlSig, data); vErr == nil {
			return pk.KeyID, env, nil
		} else {
			lastErr = vErr
		}
	}
	return "", nil, lastErr
}

// ParseReleaseKeyring parses a release_keyring.json payload and validates all key entries.
func ParseReleaseKeyring(raw []byte) (*ReleaseKeyring, error) {
	var kr ReleaseKeyring
	if err := json.Unmarshal(raw, &kr); err != nil {
		return nil, fmt.Errorf("parse release keyring: %w", err)
	}
	if kr.Version != 1 {
		return nil, fmt.Errorf("unsupported release keyring version %d", kr.Version)
	}
	if kr.Algorithm != HybridAlgorithm {
		return nil, fmt.Errorf("unsupported release keyring algorithm %q", kr.Algorithm)
	}
	for i, entry := range kr.Keys {
		pk, err := ParseHybridPublicKey(entry.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("release keyring key[%d]: %w", i, err)
		}
		if strings.TrimSpace(entry.ID) != "" && strings.ToLower(strings.TrimSpace(entry.ID)) != pk.KeyID {
			return nil, fmt.Errorf("release keyring key[%d] id %q does not match public key id %q", i, entry.ID, pk.KeyID)
		}
	}
	return &kr, nil
}

// EmbeddedPublicKeys returns the official public keys embedded in release_keyring.json.
func EmbeddedPublicKeys() ([]string, error) {
	return embeddedPublicKeysFromJSON(embeddedReleaseKeyringJSON)
}

func embeddedPublicKeysFromJSON(raw []byte) ([]string, error) {
	kr, err := ParseReleaseKeyring(raw)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(kr.Keys))
	for _, entry := range kr.Keys {
		out = append(out, strings.TrimSpace(entry.PublicKey))
	}
	return out, nil
}

// SplitPublicKeys splits comma- or newline-separated hybrid public keys, preserving order and deduplicating.
func SplitPublicKeys(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, ",", "\n")
	seen := make(map[string]struct{})
	var keys []string
	for _, line := range strings.Split(raw, "\n") {
		k := strings.TrimSpace(line)
		if k == "" || strings.HasPrefix(k, "#") {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	return keys
}

func validatePublicKeys(keys []string) error {
	for i, k := range keys {
		if _, err := ParseHybridPublicKey(k); err != nil {
			return fmt.Errorf("invalid trusted public key[%d]: %w", i, err)
		}
	}
	return nil
}

// ResolveTrustedPublicKeys builds and validates the effective trusted public keyring with
// strict fail-closed semantics:
//  1. Explicit call-site override keys (CLI/tests) — when provided, ONLY these are trusted.
//  2. Server config / environment overrides (UPDATE_PUBLIC_KEYS / UPDATE_PUBLIC_KEY) — when set, ONLY these are trusted.
//  3. Build-time DefaultPublicKeysCSV + embedded official release_keyring.json.
//
// Any malformed public key or corrupt embedded release_keyring.json returns an error rather
// than silently downgrading to unsigned SHA-256 verification.
func ResolveTrustedPublicKeys(cfg *core.Config, explicitKeys ...string) ([]string, error) {
	return resolveTrustedPublicKeys(cfg, embeddedReleaseKeyringJSON, true, explicitKeys...)
}

func resolveTrustedPublicKeys(cfg *core.Config, embeddedJSON []byte, includeEmbedded bool, explicitKeys ...string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		for _, k := range SplitPublicKeys(raw) {
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}

	// 1. Explicit call-site override
	for _, k := range explicitKeys {
		add(k)
	}
	if len(out) > 0 {
		if err := validatePublicKeys(out); err != nil {
			return nil, err
		}
		return out, nil
	}

	// 2. Server config / env override
	if cfg != nil {
		for _, k := range cfg.UpdatePublicKeys {
			add(k)
		}
		add(cfg.UpdatePublicKey)
	}
	if len(out) > 0 {
		if err := validatePublicKeys(out); err != nil {
			return nil, err
		}
		return out, nil
	}

	// 3. Build-time ldflags + embedded official release keyring
	add(DefaultPublicKeysCSV)
	if includeEmbedded {
		embedded, err := embeddedPublicKeysFromJSON(embeddedJSON)
		if err != nil {
			return nil, fmt.Errorf("load embedded release keyring: %w", err)
		}
		for _, k := range embedded {
			add(k)
		}
	}
	if err := validatePublicKeys(out); err != nil {
		return nil, err
	}
	return out, nil
}

// KeyringIDs returns the parsed key IDs for display in Admin UI / CLI.
func KeyringIDs(pubKeys []string) []string {
	ids := make([]string, 0, len(pubKeys))
	for _, k := range pubKeys {
		if pk, err := ParseHybridPublicKey(k); err == nil {
			ids = append(ids, pk.KeyID)
		}
	}
	return ids
}
