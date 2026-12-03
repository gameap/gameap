package application

import (
	"testing"

	"github.com/gameap/gameap/internal/config"
	"github.com/gameap/gameap/pkg/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckSecrets(t *testing.T) {
	t.Parallel()

	const strongSecret = "0123456789abcdef0123456789abcdef"

	tests := []struct {
		name          string
		authSecret    string
		encryptionKey string
		wantErr       error
	}{
		{
			name:          "docker_compose_defaults_refused",
			authSecret:    "change-me-in-production",
			encryptionKey: "change-me-in-production",
			wantErr:       auth.ErrSecretKeyPlaceholder,
		},
		{
			name:          "short_auth_secret_refused",
			authSecret:    "short-secret",
			encryptionKey: strongSecret,
			wantErr:       auth.ErrSecretKeyTooShort,
		},
		{
			name:          "strong_secrets_accepted",
			authSecret:    strongSecret,
			encryptionKey: strongSecret,
		},
		{
			name:       "empty_encryption_key_accepted",
			authSecret: strongSecret,
		},
		{
			name:          "placeholder_encryption_key_only_reported",
			authSecret:    strongSecret,
			encryptionKey: "change-me-in-production",
		},
		{
			name:          "short_encryption_key_only_reported",
			authSecret:    strongSecret,
			encryptionKey: "short-key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkSecrets(&config.Config{AuthSecret: tt.authSecret, EncryptionKey: tt.encryptionKey})

			if tt.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
			assert.Contains(t, err.Error(), "AUTH_SECRET")
		})
	}
}

func TestAuthSecretRotationHint(t *testing.T) {
	t.Parallel()

	t.Run("mentions_two_factor_secrets_without_encryption_key", func(t *testing.T) {
		t.Parallel()

		hint := authSecretRotationHint(&config.Config{AuthSecret: "short"})

		assert.Contains(t, hint, "set ENCRYPTION_KEY to the current AUTH_SECRET value")
	})

	t.Run("omits_two_factor_note_with_encryption_key", func(t *testing.T) {
		t.Parallel()

		hint := authSecretRotationHint(&config.Config{AuthSecret: "short", EncryptionKey: "key"})

		assert.NotContains(t, hint, "ENCRYPTION_KEY")
		assert.Contains(t, hint, "openssl rand -base64 32")
	})
}
