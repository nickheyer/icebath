// 1Password as a store of a profile's secrets: variables bound to op:// references, resolved through the op program
package secrets

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
)

const (
	// Fix of an op program that is not there
	InstallHint = "Install the 1Password command line tool from " + onepasswordconfig.Docs + ", or set Program of 1Password in /secrets to " +
		"the path of op."
	authRemedy = "Replace the token of 1Password in /secrets with a new service account token for {token_env}, or run op signin to sign in."
	emptyHint  = "Add a variable under 1Password's Variables in /secrets, such as OPENAI_API_KEY from op://Private/OpenAI/credential."
)

func Register(registry *secrets.Registry) *Store {
	store := &Store{registry: registry, cache: &secrets.Cache{Name: cacheName}}
	registry.Register(secrets.Sources{store})
	return store
}

// Host the store's source is registered in
func (s *Store) Host() *secrets.Secrets {
	return s.registry.Host()
}

func (s *Store) Spec() secrets.Spec {
	return secrets.Spec{Name: onepasswordconfig.Name, Label: "1Password", Short: "1Password", Shape: secrets.Mapped, Scheme: "op",
		Example: "op://Private/OpenAI/credential", Find: "Copy Secret Reference on a field in 1Password gives it.",
		TokenSetting: onepasswordconfig.TokenSetting, TokenEnv: onepasswordconfig.DefaultTokenEnv,
		Hints: map[secrets.Failure]string{secrets.AuthFailed: authRemedy, secrets.AuthExpired: authRemedy, secrets.BinaryMissing: InstallHint,
			secrets.NotConfigured: emptyHint}}
}

// Variable holding the service account token for the profile
func (s *Store) TokenEnv(cfg *config.Config) string {
	return s.Host().TokenEnv(cfg, s.Spec())
}

// Variable holding the service account token for the profile as its setting is written, every ${NAME} kept: what a user is shown of it
func (s *Store) WrittenTokenEnv(cfg *config.Config) string {
	return s.Host().WrittenTokenEnv(cfg, s.Spec())
}

// Why the op program the settings name is not there, the program named as its setting is written
func Missing(pinned string) string {
	if pinned != "" {
		return fmt.Sprintf("%s, the op program of 1Password, is not a program icebath can run.", pinned)
	}
	return "op, the 1Password command line tool, is not installed."
}

// The op program the profile pins, as it reads and as a user wrote it, empty for none
func Pinned(cfg *config.Config) (read, written string) {
	read = strings.TrimSpace(cfg.GetString(onepasswordconfig.Binary))
	return read, strings.TrimSpace(cast.ToString(cfg.Written(onepasswordconfig.Binary)))
}

// What keeps 1Password from filling anything: its program, a sign-in of op or a token, then a variable bound to a reference. Whether op is
// signed in is what op said of it a moment ago, asked again when the fetch is fresh
func (s *Store) Needs(ctx context.Context, f secrets.Fetch) (string, string) {
	cfg := f.Config
	pinned, shown := Pinned(cfg)
	op := Find(pinned, SearchPath(f.Env))
	if op == "" {
		return "Needs the op program", Missing(shown)
	}
	if strings.TrimSpace(f.Env[s.TokenEnv(cfg)]) == "" {
		if !s.signedIn(ctx, op, strings.TrimSpace(cfg.GetString(onepasswordconfig.Account)), f.Env, f.Fresh) {
			return "Needs a sign-in", "op is not signed in, and no service account token is kept."
		}
	}
	if valid, _ := Validate(References(cfg), nil); len(valid) == 0 {
		return "Needs a variable", "It does not set any variables yet."
	}
	return "", ""
}

func (s *Store) Fetch(ctx context.Context, f secrets.Fetch) secrets.Result {
	cfg := f.Config
	written := WrittenReferences(cfg)
	valid, warnings := Validate(References(cfg), written)
	if len(valid) == 0 {
		if len(warnings) == 0 {
			return secrets.Failed("1Password is on, but no variable is set from it yet.", secrets.NotConfigured)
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
