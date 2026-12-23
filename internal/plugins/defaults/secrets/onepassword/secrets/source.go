package secrets

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// InstallHint says how to install op, or point the store at it.
	InstallHint = "Install the 1Password CLI from " + onepasswordconfig.Docs + ", or set " + onepasswordconfig.Binary + " to where op is " +
		"with /settings."
	// SignInHint says how to sign op in without a token.
	SignInHint = "Turn on Integrate with 1Password CLI in the 1Password app, or run op signin on the computer icebath runs on."
	authRemedy = "Replace the 1Password token in {token_env} from your icebath client, or sign op in. " + SignInHint
	emptyHint  = "Map a variable with /secrets set " + onepasswordconfig.Name + " OPENAI_API_KEY op://Private/OpenAI/credential."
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

// Describe says the op program, the account op signs in to and the store's own settings, giving a setting written as a ${NAME}
// reference as written.
func (s *Store) Describe(ctx context.Context, f secrets.Fetch) []secrets.Fact {
	cfg := f.Config
	pinned, shown := Pinned(cfg)
	program := Missing(shown)
	if op := Find(pinned, SearchPath(f.Env)); op != "" {
		program = op + ", " + secrets.Version(ctx, op, nil)
	}
	account := strings.TrimSpace(cfg.GetString(onepasswordconfig.Account))
	override := "Off"
	if cfg.GetBool(onepasswordconfig.Override) {
		override = "On"
	}
	return []secrets.Fact{
		{Label: "Program", Value: program},
		{Label: "Account", Value: secrets.AsWritten(cfg, onepasswordconfig.Account, cmp.Or(account, "The account op uses by default"))},
		{Label: "Override existing", Value: secrets.AsWritten(cfg, onepasswordconfig.Override, override)},
		{Label: "Cache", Value: secrets.AsWritten(cfg, onepasswordconfig.CacheTTL, strs.Span(cfg.GetDuration(onepasswordconfig.CacheTTL)))},
	}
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
