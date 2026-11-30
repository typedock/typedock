package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/typedock/typedock/internal/core"
)

const (
	totpPeriodSeconds = 30
	totpDigits        = 6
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
	code = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), " ", ""), "-", "")
	if len(code) != totpDigits {
		return false
	}
	for _, delta := range []time.Duration{-totpPeriodSeconds * time.Second, 0, totpPeriodSeconds * time.Second} {
		expected, err := TOTPCode(secret, at.Add(delta))
		if err != nil {
			return false
		}
		if subtle.ConstantTimeCompare([]byte(code), []byte(expected)) == 1 {
			return true
		}
	}
	return false
}

// GetTOTPSecret loads a user's stored TOTP secret and enabled flag.
func (s *Service) GetTOTPSecret(userID string) (string, bool, error) {
	var sec sql.NullString
	var enabled int
	err := s.db.QueryRow(`SELECT two_factor_secret, two_factor_enabled FROM users WHERE id = ? LIMIT 1`, userID).Scan(&sec, &enabled)
	if err != nil {
		return "", false, err
	}
	return sec.String, enabled != 0, nil
}

// EnableTOTP verifies code against secret and activates 2FA on the user account.
func (s *Service) EnableTOTP(userID, secret, code string) error {
	secret = strings.ToUpper(strings.TrimSpace(secret))
	if secret == "" {
		return errors.New("totp secret is required")
	}
	if !VerifyTOTP(secret, code, time.Now().UTC()) {
		return errors.New("invalid 6-digit verification code")
	}
	_, err := s.db.Exec(
		`UPDATE users SET two_factor_secret = ?, two_factor_enabled = 1, updated_at = ? WHERE id = ?`,
		secret, core.NowUTC(), userID,
	)
	return err
}

// DisableTOTP removes the user's TOTP secret and disables 2FA.
func (s *Service) DisableTOTP(userID string) error {
	_, err := s.db.Exec(
		`UPDATE users SET two_factor_secret = NULL, two_factor_enabled = 0, updated_at = ? WHERE id = ?`,
		core.NowUTC(), userID,
	)
	return err
}

// VerifyUserTOTP checks code against the user's enabled TOTP secret.
func (s *Service) VerifyUserTOTP(userID, code string) bool {
	secret, enabled, err := s.GetTOTPSecret(userID)
	if err != nil || !enabled || secret == "" {
		return false
	}
	return VerifyTOTP(secret, code, time.Now().UTC())
}
