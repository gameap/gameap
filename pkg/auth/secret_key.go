package auth

import (
	"strings"

	"github.com/pkg/errors"
)

// MinSecretKeyLength is the shortest token-signing secret accepted, counted in
// bytes after DecodeWithPrefix. It is the size of a PASETO v4.local key.
const MinSecretKeyLength = 32

var (
	ErrSecretKeyPlaceholder = errors.New("secret is a placeholder value published in GameAP examples")
	ErrSecretKeyTooShort    = errors.New("secret is too short")
)

// placeholderSecrets are values that GameAP's compose files and documentation
// have shipped as examples. Anyone can read them, so a key equal to one of them
// is not a secret: with AUTH_SECRET known, a session token for any user can be
// forged.
var placeholderSecrets = map[string]struct{}{
	"change-me-in-production":                 {},
	"change-me-to-random-32-char-key":         {},
	"change-me-to-random-32-char-secret":      {},
	"your-secret-key":                         {},
	"your-auth-secret":                        {},
	"your-secure-encryption-key-here":         {},
	"your-secure-auth-secret-here":            {},
	"your-random-32-char-encryption-key-here": {},
	"your-random-32-char-auth-secret-here":    {},
}

var placeholderMarkers = []string{"change-me", "changeme", "change_me"}

// IsPlaceholderSecret reports whether secret is one of the example values
// GameAP has published, or an obvious edit of one ("change-me-...").
func IsPlaceholderSecret(secret string) bool {
	normalized := strings.ToLower(strings.TrimSpace(secret))
	if normalized == "" {
		return false
	}

	if _, ok := placeholderSecrets[normalized]; ok {
		return true
	}

	for _, marker := range placeholderMarkers {
		if strings.Contains(normalized, marker) {
			return true
		}
	}

	return false
}

// ValidateSecretKey rejects a token-signing secret that is a published
// placeholder or shorter than MinSecretKeyLength bytes once decoded. The
// "base64:" and "ascii85:" prefixes are honoured the same way the auth
// services decode the key.
func ValidateSecretKey(secret string) error {
	if IsPlaceholderSecret(secret) {
		return ErrSecretKeyPlaceholder
	}

	if n := len(DecodeWithPrefix([]byte(secret))); n < MinSecretKeyLength {
		return errors.WithMessagef(ErrSecretKeyTooShort, "%d bytes, at least %d required", n, MinSecretKeyLength)
	}

	return nil
}
