package auth

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsPlaceholderSecret(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		secret string
		want   bool
	}{
		{name: "docker_compose_default", secret: "change-me-in-production", want: true},
		{name: "env_example_auth_secret", secret: "change-me-to-random-32-char-secret", want: true},
		{name: "env_example_encryption_key", secret: "change-me-to-random-32-char-key", want: true},
		{name: "docker_md_example", secret: "your-random-32-char-auth-secret-here", want: true},
		{name: "readme_example", secret: "your-secure-auth-secret-here", want: true},
		{name: "docker_run_example", secret: "your-auth-secret", want: true},
		{name: "upper_case_with_spaces", secret: "  CHANGE-ME-IN-PRODUCTION ", want: true},
		{name: "edited_placeholder", secret: "change-me-in-production-but-longer-now", want: true},
		{name: "changeme_without_dash", secret: "changeme0123456789abcdef0123456789", want: true},
		{name: "empty", secret: "", want: false},
		{name: "random_base64", secret: "base64:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))), want: false},
		{name: "random_hex", secret: "9f2c4e1a7b3d5f6081a2c3e4f5061728", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, IsPlaceholderSecret(tt.secret))
		})
	}
}

func TestValidateSecretKey(t *testing.T) {
	t.Parallel()

	key32 := []byte("0123456789abcdef0123456789abcdef")

	tests := []struct {
		name    string
		secret  string
		wantErr error
	}{
		{
			name:    "docker_compose_default_rejected",
			secret:  "change-me-in-production",
			wantErr: ErrSecretKeyPlaceholder,
		},
		{
			name:    "long_placeholder_rejected",
			secret:  "your-random-32-char-auth-secret-here",
			wantErr: ErrSecretKeyPlaceholder,
		},
		{
			name:    "empty_rejected",
			secret:  "",
			wantErr: ErrSecretKeyTooShort,
		},
		{
			name:    "short_raw_rejected",
			secret:  "my-short-auth-secret",
			wantErr: ErrSecretKeyTooShort,
		},
		{
			name:    "base64_decoding_to_16_bytes_rejected",
			secret:  "base64:" + base64.StdEncoding.EncodeToString(key32[:16]),
			wantErr: ErrSecretKeyTooShort,
		},
		{
			name:   "raw_32_bytes_accepted",
			secret: string(key32),
		},
		{
			name:   "base64_32_bytes_accepted",
			secret: "base64:" + base64.StdEncoding.EncodeToString(key32),
		},
		{
			name:   "raw_longer_than_32_bytes_accepted",
			secret: string(key32) + string(key32),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateSecretKey(tt.secret)

			if tt.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}
