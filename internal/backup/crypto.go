package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	totpEncPrefix     = "enc:v1:"
	mailEncPrefix     = "v1:"
	externalEncPrefix = "v1:"
)

func deriveScopedKey(domain, appKey string) []byte {
	sum := sha256.Sum256([]byte(domain + appKey))
	return sum[:]
}

func sealAESGCM(key []byte, prefix, plain string) (string, error) {
	block, err := aes.NewCipher(key)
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
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func openAESGCM(key []byte, prefix, payload string) (string, error) {
	if !strings.HasPrefix(payload, prefix) {
		return "", errors.New("unsupported encrypted envelope prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(payload, prefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// resealTOTPSecret decrypts a stored TOTP secret using sourceAppKey and re-encrypts it with destAppKey.
func resealTOTPSecret(stored, sourceAppKey, destAppKey string) (string, error) {
	if strings.TrimSpace(stored) == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, totpEncPrefix) {
		// Legacy plaintext TOTP secret: seal under destAppKey if available.
		if strings.TrimSpace(destAppKey) == "" {
			return stored, nil
		}
		return sealAESGCM(deriveScopedKey("typedock:totp:v1:", destAppKey), totpEncPrefix, stored)
	}
	if strings.TrimSpace(sourceAppKey) == "" || strings.TrimSpace(destAppKey) == "" {
		return "", errors.New("missing app key for TOTP re-sealing")
	}
	if sourceAppKey == destAppKey {
		return stored, nil
	}
	plain, err := openAESGCM(deriveScopedKey("typedock:totp:v1:", sourceAppKey), totpEncPrefix, stored)
	if err != nil {
		return "", fmt.Errorf("decrypt TOTP secret: %w", err)
	}
	return sealAESGCM(deriveScopedKey("typedock:totp:v1:", destAppKey), totpEncPrefix, plain)
}

// resealMailSecret decrypts mail.smtp_password_enc using sourceAppKey and re-encrypts it with destAppKey.
func resealMailSecret(stored, sourceAppKey, destAppKey string) (string, error) {
	if strings.TrimSpace(stored) == "" {
		return "", nil
	}
	if strings.TrimSpace(sourceAppKey) == "" || strings.TrimSpace(destAppKey) == "" {
		return "", errors.New("missing app key for mail secret re-sealing")
	}
	if sourceAppKey == destAppKey {
		return stored, nil
	}
	plain, err := openAESGCM(deriveScopedKey("typedock-mail-secret:", sourceAppKey), mailEncPrefix, stored)
	if err != nil {
		return "", fmt.Errorf("decrypt mail secret: %w", err)
	}
	return sealAESGCM(deriveScopedKey("typedock-mail-secret:", destAppKey), mailEncPrefix, plain)
}

// resealExternalCredentials decrypts external_source_credentials.payload and re-encrypts it with destAppKey.
func resealExternalCredentials(stored, sourceAppKey, destAppKey string) (string, error) {
	if strings.TrimSpace(stored) == "" {
		return "", nil
	}
	if strings.TrimSpace(sourceAppKey) == "" || strings.TrimSpace(destAppKey) == "" {
		return "", errors.New("missing app key for external credentials re-sealing")
	}
	if sourceAppKey == destAppKey {
		return stored, nil
	}
	plain, err := openAESGCM(deriveScopedKey("typedock-external-creds:", sourceAppKey), externalEncPrefix, stored)
	if err != nil {
		return "", fmt.Errorf("decrypt external credentials: %w", err)
	}
	return sealAESGCM(deriveScopedKey("typedock-external-creds:", destAppKey), externalEncPrefix, plain)
}
