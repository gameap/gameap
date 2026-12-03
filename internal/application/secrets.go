package application

import (
	"log/slog"

	"github.com/gameap/gameap/internal/config"
	"github.com/gameap/gameap/pkg/auth"
	"github.com/pkg/errors"
)

const secretGenerateHint = "generate one with `openssl rand -base64 32` and set it as base64:<output>"

// checkSecrets refuses an AUTH_SECRET that anyone could know: it is the key of
// every session token, so knowing it means forging a session for any user,
// administrators included.
//
// A weak ENCRYPTION_KEY is only reported. It protects data at rest, and
// replacing it makes the values already encrypted with it (two-factor secrets,
// node passwords, plugin secrets) unreadable, so the operator has to choose
// when to rotate it.
func checkSecrets(cfg *config.Config) error {
	if err := auth.ValidateSecretKey(cfg.AuthSecret); err != nil {
		return errors.WithMessage(err, "AUTH_SECRET")
	}

	if cfg.EncryptionKey == "" {
		return nil
	}

	if auth.IsPlaceholderSecret(cfg.EncryptionKey) {
		slog.Error(
			"ENCRYPTION_KEY is a placeholder value published in GameAP examples: "+
				"anyone who gets a copy of the database can decrypt two-factor secrets, "+
				"node passwords and plugin secrets. Replacing it makes the values already "+
				"encrypted with it unreadable, and users with two-factor authentication "+
				"can no longer sign in until it is reset for them",
			slog.String("hint", secretGenerateHint),
		)

		return nil
	}

	if n := len(auth.DecodeWithPrefix([]byte(cfg.EncryptionKey))); n < auth.MinSecretKeyLength {
		slog.Warn(
			"ENCRYPTION_KEY is shorter than 32 bytes",
			slog.Int("length", n),
			slog.String("hint", secretGenerateHint),
		)
	}

	return nil
}

// authSecretRotationHint is logged when the panel refuses to start because of
// AUTH_SECRET. Without ENCRYPTION_KEY the two-factor secrets are encrypted with
// a key derived from AUTH_SECRET, so the old value must move to ENCRYPTION_KEY
// or no user with two-factor authentication can sign in.
func authSecretRotationHint(cfg *config.Config) string {
	hint := secretGenerateHint + ". Changing AUTH_SECRET signs out every user"

	if cfg.EncryptionKey == "" {
		hint += ". ENCRYPTION_KEY is empty, so two-factor secrets are encrypted with the current " +
			"AUTH_SECRET: set ENCRYPTION_KEY to the current AUTH_SECRET value before replacing it"
	}

	return hint
}
