package auth

// Single-use recovery codes for a lost authenticator (ADR-0017). Moved out of totp.go unchanged.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// newRecoveryCode returns a code like "k3f9-a82d-77qz" (random, 60 bits).
func newRecoveryCode() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	h := hex.EncodeToString(b)[:12]
	return h[0:4] + "-" + h[4:8] + "-" + h[8:12], nil
}

func hashRecovery(code string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(code))))
	return hex.EncodeToString(sum[:])
}
