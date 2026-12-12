package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/typedock/typedock/internal/core"
)

const (
	totpPeriodSeconds       = 30
	totpDigits              = 6
	totpEncPrefix           = "enc:v1:"
	pendingTOTPSecretMaxAge = 15 * time.Minute
)

// GenerateTOTPSecret generates a cryptographically random 160-bit Base32 secret (RFC 6238).
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw), nil
}

// TOTPAuthURI constructs a standard otpauth://totp/... URI for authenticator apps.
func TOTPAuthURI(issuer, accountEmail, secret string) string {
	if issuer == "" {
		issuer = "TypeDock"
	}
	label := url.PathEscape(issuer + ":" + accountEmail)
	q := url.Values{}
	q.Set("secret", strings.ToUpper(strings.TrimSpace(secret)))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", "30")
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// TOTPQRCodeDataURI generates a local PNG QR code for an otpauth:// URI
// and returns it as a data:image/png;base64,... string without calling any external service.
func TOTPQRCodeDataURI(otpauthURI string) (string, error) {
	if strings.TrimSpace(otpauthURI) == "" {
		return "", errors.New("empty otpauth URI")
	}
	png, err := qrcode.Encode(otpauthURI, qrcode.Medium, 200)
	if err != nil {
		return "", err
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png), nil
}

// TOTPCode computes the 6-digit RFC 6238 TOTP code for secret at timestamp at.
func TOTPCode(secret string, at time.Time) (string, error) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(clean)
	if err != nil {
		// Retry with standard padding in case secret was padded
		key, err = base32.StdEncoding.DecodeString(clean)
		if err != nil {
			return "", fmt.Errorf("invalid base32 totp secret: %w", err)
		}
	}

	counter := uint64(at.UTC().Unix() / totpPeriodSeconds)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)

	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	codeInt := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	otp := codeInt % 1000000
	return fmt.Sprintf("%06d", otp), nil
}

// VerifyTOTP validates a 6-digit TOTP code allowing ±1 time step (30s) clock skew.
func VerifyTOTP(secret, code string, at time.Time) bool {
	_, ok := verifyTOTPWithStep(secret, code, at)
	return ok
}

func verifyTOTPWithStep(secret, code string, at time.Time) (int64, bool) {
	code = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), " ", ""), "-", "")
	if len(code) != totpDigits {
		return 0, false
	}
	for _, delta := range []time.Duration{-totpPeriodSeconds * time.Second, 0, totpPeriodSeconds * time.Second} {
		t := at.UTC().Add(delta)
		expected, err := TOTPCode(secret, t)
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(code), []byte(expected)) == 1 {
			return t.Unix() / totpPeriodSeconds, true
		}
	}
	return 0, false
}

func (s *Service) totpAESKey() []byte {
	material := s.encryptionKey
	if material == "" {
		material = s.secret
	}
	sum := sha256.Sum256([]byte("typedock:totp:v1:" + material))
	return sum[:]
}

func (s *Service) encryptTOTPSecret(plain string) (string, error) {
	block, err := aes.NewCipher(s.totpAESKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return totpEncPrefix + base64.StdEncoding.EncodeToString(ciphertext), nil
}

func (s *Service) decryptTOTPSecret(stored string) (string, error) {
	if !strings.HasPrefix(stored, totpEncPrefix) {
		// Legacy plaintext secret: transparently supported on upgrade.
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, totpEncPrefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.totpAESKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("corrupted encrypted totp secret")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// SignPendingTOTPSecret creates a time-limited HMAC token binding a server-generated
// pending TOTP secret to userID so clients cannot supply arbitrary secrets during setup.
func (s *Service) SignPendingTOTPSecret(userID, secret string) string {
	exp := time.Now().UTC().Add(pendingTOTPSecretMaxAge).Unix()
	expStr := strconv.FormatInt(exp, 10)
	return expStr + "." + s.computePendingTOTPMAC(userID, strings.ToUpper(strings.TrimSpace(secret)), expStr)
}

// VerifyPendingTOTPSecret validates the HMAC signature produced by SignPendingTOTPSecret.
func (s *Service) VerifyPendingTOTPSecret(userID, secret, sig string) bool {
	parts := strings.SplitN(strings.TrimSpace(sig), ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().UTC().Unix() > exp {
		return false
	}
	expected := s.computePendingTOTPMAC(userID, strings.ToUpper(strings.TrimSpace(secret)), parts[0])
	return hmac.Equal([]byte(parts[1]), []byte(expected))
}

func (s *Service) computePendingTOTPMAC(userID, secret, expStr string) string {
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte("totp-setup:" + userID + ":" + secret + ":" + expStr))
	return hex.EncodeToString(mac.Sum(nil))
}

// GetTOTPSecret loads a user's stored TOTP secret (decrypting enc:v1: values transparently)
// and enabled flag.
func (s *Service) GetTOTPSecret(userID string) (string, bool, error) {
	var sec sql.NullString
	var enabled int
	err := s.db.QueryRow(`SELECT two_factor_secret, two_factor_enabled FROM users WHERE id = ? LIMIT 1`, userID).Scan(&sec, &enabled)
	if err != nil {
		return "", false, err
	}
	if !sec.Valid || sec.String == "" {
		return "", enabled != 0, nil
	}
	plain, err := s.decryptTOTPSecret(sec.String)
	if err != nil {
		return "", enabled != 0, err
	}
	return plain, enabled != 0, nil
}

// EnableTOTP verifies code against secret, encrypts secret at rest, and activates 2FA on the user account.
// Refuses to overwrite an already-enabled 2FA secret without disabling first.
func (s *Service) EnableTOTP(userID, secret, code string) error {
	secret = strings.ToUpper(strings.TrimSpace(secret))
	if secret == "" {
		return errors.New("totp secret is required")
	}
	if _, alreadyEnabled, err := s.GetTOTPSecret(userID); err == nil && alreadyEnabled {
		return errors.New("two-factor authentication is already enabled; disable it first")
	}
	step, ok := verifyTOTPWithStep(secret, code, time.Now().UTC())
	if !ok {
		return errors.New("invalid 6-digit verification code")
	}
	encrypted, err := s.encryptTOTPSecret(secret)
	if err != nil {
		return fmt.Errorf("encrypt totp secret: %w", err)
	}
	_, err = s.db.Exec(
		`UPDATE users SET two_factor_secret = ?, two_factor_enabled = 1, updated_at = ? WHERE id = ?`,
		encrypted, core.NowUTC(), userID,
	)
	if err != nil {
		return err
	}
	s.totpMu.Lock()
	if s.usedTOTPSteps == nil {
		s.usedTOTPSteps = make(map[string]int64)
	}
	s.usedTOTPSteps[userID] = step
	s.totpMu.Unlock()
	return nil
}

// DisableTOTP removes the user's TOTP secret and disables 2FA.
func (s *Service) DisableTOTP(userID string) error {
	_, err := s.db.Exec(
		`UPDATE users SET two_factor_secret = NULL, two_factor_enabled = 0, updated_at = ? WHERE id = ?`,
		core.NowUTC(), userID,
	)
	if err == nil {
		s.totpMu.Lock()
		delete(s.usedTOTPSteps, userID)
		s.totpMu.Unlock()
	}
	return err
}

// VerifyUserTOTP checks code against the user's enabled TOTP secret and blocks replay
// of codes from the same or earlier 30-second time step.
func (s *Service) VerifyUserTOTP(userID, code string) bool {
	secret, enabled, err := s.GetTOTPSecret(userID)
	if err != nil || !enabled || secret == "" {
		return false
	}
	step, ok := verifyTOTPWithStep(secret, code, time.Now().UTC())
	if !ok {
		return false
	}
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	if s.usedTOTPSteps == nil {
		s.usedTOTPSteps = make(map[string]int64)
	}
	if last, exists := s.usedTOTPSteps[userID]; exists && step <= last {
		return false
	}
	s.usedTOTPSteps[userID] = step
	return true
}
