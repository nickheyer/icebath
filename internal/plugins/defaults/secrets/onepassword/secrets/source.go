// Package secrets integrates 1Password op:// secret references with the secrets registry.
package secrets

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
)

const (
	// InstallHint describes how to install or configure the op CLI.
	InstallHint = "Install the 1Password CLI from " + onepasswordconfig.Docs + ", or set Program under 1Password in /secrets."
	authRemedy  = "Replace the 1Password token in /secrets for {token_env}, or run 'op signin' to sign in."
	emptyHint   = "Add a variable under 1Password Variables in /secrets, such as OPENAI_API_KEY=op://Private/OpenAI/credential."
)

func Register(registry *secrets.Registry) *Store {
	store := &Store{registry: registry, cache: &secrets.Cache{Name: cacheName}}
	registry.Register(secrets.Sources{store})
	return store
}

// Host returns the parent secrets manager.
func (s *Store) Host() *secrets.Secrets {
	return s.registry.Host()
}

func (s *Store) Spec() secrets.Spec {
	return secrets.Spec{Name: onepasswordconfig.Name, Label: "1Password", Short: "1Password", Shape: secrets.Mapped, Scheme: "op",
		Example: "op://Private/OpenAI/credential", Find: "Use 'Copy Secret Reference' on a field in 1Password.",
		TokenSetting: onepasswordconfig.TokenSetting, TokenEnv: onepasswordconfig.DefaultTokenEnv,
		Hints: map[secrets.Failure]string{secrets.AuthFailed: authRemedy, secrets.AuthExpired: authRemedy, secrets.BinaryMissing: InstallHint,
			secrets.NotConfigured: emptyHint}}
}

// TokenEnv returns the configured environment variable name for the service account token.
func (s *Store) TokenEnv(cfg *config.Config) string {
	return s.Host().TokenEnv(cfg, s.Spec())
}

// WrittenTokenEnv returns the unexpanded token environment variable name for display.
func (s *Store) WrittenTokenEnv(cfg *config.Config) string {
	return s.Host().WrittenTokenEnv(cfg, s.Spec())
}

// Missing formats an error message for a missing or non-executable op binary.
func Missing(pinned string) string {
	if pinned != "" {
		return fmt.Sprintf("%s, the 1Password CLI binary, is not executable.", pinned)
	}
	return "The 1Password CLI (op) is not installed."
}

// Pinned returns the configured op binary path in both expanded and raw written forms.
func Pinned(cfg *config.Config) (read, written string) {
	if raw := strings.TrimSpace(cfg.GetString(onepasswordconfig.Binary)); raw != "" {
		read = cmp.Or(strings.TrimSpace(cfg.GetPath(onepasswordconfig.Binary)), raw)
	}
	return read, strings.TrimSpace(cast.ToString(cfg.Written(onepasswordconfig.Binary)))
}

// Needs reports missing prerequisites for 1Password: the op binary, authentication, and at least one valid reference.
func (s *Store) Needs(ctx context.Context, f secrets.Fetch) (string, string) {
	cfg := f.Config
	pinned, shown := Pinned(cfg)
	op := Find(pinned, SearchPath(f.Env))
	if op == "" {
		return "Needs op CLI", Missing(shown)
	}
	if strings.TrimSpace(f.Env[s.TokenEnv(cfg)]) == "" {
		if !s.signedIn(ctx, op, strings.TrimSpace(cfg.GetString(onepasswordconfig.Account)), f.Env, f.Fresh) {
			return "Needs sign-in", "op is not signed in and no service account token is configured."
		}
	}
	if valid, _ := Validate(References(cfg), nil); len(valid) == 0 {
		return "Needs variables", "No variables are configured yet."
	}
	return "", ""
}

func (s *Store) Fetch(ctx context.Context, f secrets.Fetch) secrets.Result {
	cfg := f.Config
	written := WrittenReferences(cfg)
	valid, warnings := Validate(References(cfg), written)
	if len(valid) == 0 {
		if len(warnings) == 0 {
			return secrets.Failed("1Password is enabled, but no variables are configured.", secrets.NotConfigured)
		}
		return secrets.Result{Secrets: map[string]string{}, Warnings: warnings}
	}
	pinned, shown := Pinned(cfg)
	op := Find(pinned, SearchPath(f.Env))
	if op == "" {
		result := secrets.Failed(Missing(shown), secrets.BinaryMissing)
		result.Warnings = warnings
		return result
	}
	got, more, err := s.Pull(ctx, Pull{References: valid, Written: written,
		Account: strings.TrimSpace(cfg.GetString(onepasswordconfig.Account)), TokenEnv: s.TokenEnv(cfg), Binary: op,
		Dir: cfg.ProfileDir(cfg.Profile()), TTL: cfg.GetDuration(onepasswordconfig.CacheTTL), Cache: !f.Fresh, Env: f.Env})
	if err != nil {
		result := secrets.Failed(err.Error(), secrets.Classify(err.Error(), rules))
		result.Warnings, result.Binary = warnings, op
		return result
	}
	return secrets.Result{Secrets: got, Warnings: append(warnings, more...), Binary: op}
}
