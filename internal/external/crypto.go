package external

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const encPrefix = "v1:"

func deriveAESKey(appKey string) []byte {
	sum := sha256.Sum256([]byte("typedock-external-creds:" + appKey))
	return sum[:]
}

// EncryptCredentials encrypts a credential key-value map with AES-256-GCM derived from APP_KEY.
func EncryptCredentials(appKey string, creds map[string]string) (string, error) {
	if len(creds) == 0 {
		return "", nil
	}
	plaintext, err := json.Marshal(creds)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(deriveAESKey(appKey))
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
	sealed := gcm.Seal(nonce, nonce, plaintext, nil)
	return encPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptCredentials decrypts an AES-256-GCM payload encrypted with EncryptCredentials.
func DecryptCredentials(appKey, payload string) (map[string]string, error) {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return map[string]string{}, nil
	}
	if !strings.HasPrefix(payload, encPrefix) {
		return nil, errors.New("unsupported credential envelope format")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(payload, encPrefix))
	if err != nil {
		return nil, fmt.Errorf("decode credential base64: %w", err)
	}
	block, err := aes.NewCipher(deriveAESKey(appKey))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, errors.New("credential ciphertext too short")
	}
	nonce, ciphertext := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt credentials failed: %w", err)
	}
	out := map[string]string{}
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, err
	}
	return out, nil
}
