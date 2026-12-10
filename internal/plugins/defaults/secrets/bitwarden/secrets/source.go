// Package secrets implements the Bitwarden Secrets Manager secret source backed by bws.
package secrets

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const authRemedy = "Create a new access token in the Bitwarden web app under Secrets Manager › Machine accounts › Access tokens, then replace " +
	"the Bitwarden token in /secrets. If your account is in another region, run Bitwarden setup again and select that region."

// Store provides Bitwarden secret fetching shared across the secrets source, gRPC service, and CLI commands.
type Store struct {
	Bws
	registry *secrets.Registry
}

func Register(registry *secrets.Registry, pk *packages.Registry) *Store {
	store := &Store{Bws: Bws{packages: pk, cache: &secrets.Cache{Name: cacheName}}, registry: registry}
	registry.Register(secrets.Sources{store})
	return store
}

// Host returns the parent secrets registry host.
func (s *Store) Host() *secrets.Secrets {
	return s.registry.Host()
}

func (s *Store) Spec() secrets.Spec {
	return secrets.Spec{Name: bitwardenconfig.Name, Label: "Bitwarden", Short: "Bitwarden", Shape: secrets.Bulk, Scheme: "bws",
		TokenSetting: bitwardenconfig.TokenSetting, TokenEnv: bitwardenconfig.DefaultTokenEnv,
		Hints: map[secrets.Failure]string{secrets.AuthFailed: authRemedy, secrets.AuthExpired: authRemedy}}
}

// Unconfigured returns the project setting key if no Bitwarden project is configured.
func (s *Store) Unconfigured(cfg *config.Config) string {
	if strings.TrimSpace(cfg.GetString(bitwardenconfig.ProjectID)) == "" {
		return bitwardenconfig.ProjectID
	}
	return ""
}

// Needs reports missing prerequisites preventing Bitwarden from fetching secrets.
func (s *Store) Needs(ctx context.Context, f secrets.Fetch) (string, string) {
	cfg := f.Config
	switch {
	case strings.TrimSpace(f.Env[s.TokenEnv(cfg)]) == "":
		return "Needs an access token", "No access token is set in " + s.WrittenTokenEnv(cfg) + "."
	case s.Unconfigured(cfg) != "":
		return "Needs a project", "No Bitwarden project is selected."
	case !cfg.GetBool(bitwardenconfig.AutoInstall) && s.Find(ctx, cfg, false) == "":
		return "Needs bws", "bws is not installed, and Autoinstall is disabled. Install it in /programs."
	}
	return "", ""
}

// TokenEnv returns the resolved environment variable name holding the Bitwarden access token.
func (s *Store) TokenEnv(cfg *config.Config) string {
	return s.Host().TokenEnv(cfg, s.Spec())
}

// WrittenTokenEnv returns the unexpanded token variable name as written in config (preserving ${VAR} references) for display.
func (s *Store) WrittenTokenEnv(cfg *config.Config) string {
	return s.Host().WrittenTokenEnv(cfg, s.Spec())
}

func (s *Store) Fetch(ctx context.Context, f secrets.Fetch) secrets.Result {
	cfg := f.Config
	tokenEnv := s.WrittenTokenEnv(cfg)
	token := strings.TrimSpace(f.Env[s.TokenEnv(cfg)])
	if token == "" {
		return secrets.Failed(fmt.Sprintf("Bitwarden is enabled, but %s (its access token variable) is unset.", tokenEnv), secrets.NotConfigured)
	}
	if missing := s.Unconfigured(cfg); missing != "" {
		return secrets.Failed("Bitwarden is enabled, but no project is selected.", secrets.NotConfigured)
	}
	project := strings.TrimSpace(cfg.GetString(bitwardenconfig.ProjectID))
	binary := s.Find(ctx, cfg, cfg.GetBool(bitwardenconfig.AutoInstall))
	if binary == "" {
		return secrets.Failed("bws is not installed, and Bitwarden Autoinstall is disabled. Install it in /programs.", secrets.BinaryMissing)
	}
	got, warnings, err := s.Pull(ctx, cfg, Pull{Token: token, Project: project, Server: strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL)),
		Binary: binary, Dir: cfg.ProfileDir(cfg.Profile()), TTL: cfg.GetDuration(bitwardenconfig.CacheTTL), Cache: !f.Fresh,
		Encrypted: cfg.GetBool(bitwardenconfig.EncryptedOn), MaxStale: cfg.GetDuration(bitwardenconfig.EncryptedStale), Env: f.Env})
	if err != nil {
		result := secrets.Failed(err.Error(), secrets.Classify(err.Error(), rules))
		result.Binary = binary
		if result.Kind == secrets.AuthFailed {
			result.Error = fmt.Sprintf("Bitwarden rejected the access token in %s; it may be revoked, expired, or for another region. Bitwarden returned: %s",
				tokenEnv, strs.Sentence(err.Error()))
		}
		return result
	}
	return secrets.Result{Secrets: got, Warnings: warnings, Binary: binary}
}
