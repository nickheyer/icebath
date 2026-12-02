// Bitwarden Secrets Manager as a store of a profile's secrets: every secret of one project, pulled through bws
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

const authRemedy = "Make a new access token in the Bitwarden web app under Secrets Manager › Machine accounts › Access tokens, then replace the " +
	"token of Bitwarden in /secrets. If your account is in another region, set Bitwarden up again there and pick that region."

// The Bitwarden store, which the source, the service and the commands of the plugin share
type Store struct {
	Bws
	registry *secrets.Registry
}

func Register(registry *secrets.Registry, pk *packages.Registry) *Store {
	store := &Store{Bws: Bws{packages: pk, cache: &secrets.Cache{Name: cacheName}}, registry: registry}
	registry.Register(secrets.Sources{store})
	return store
}

// Host the store's source is registered in
func (s *Store) Host() *secrets.Secrets {
	return s.registry.Host()
}

func (s *Store) Spec() secrets.Spec {
	return secrets.Spec{Name: bitwardenconfig.Name, Label: "Bitwarden", Short: "Bitwarden", Shape: secrets.Bulk, Scheme: "bws",
		TokenSetting: bitwardenconfig.TokenSetting, TokenEnv: bitwardenconfig.DefaultTokenEnv,
		Hints: map[secrets.Failure]string{secrets.AuthFailed: authRemedy, secrets.AuthExpired: authRemedy}}
}

// The project secrets are pulled from, which a fetch needs, when the profile names none
func (s *Store) Unconfigured(cfg *config.Config) string {
	if strings.TrimSpace(cfg.GetString(bitwardenconfig.ProjectID)) == "" {
		return bitwardenconfig.ProjectID
	}
	return ""
}

// What keeps Bitwarden from filling anything: its access token, a project, then its program while it may not install it
func (s *Store) Needs(ctx context.Context, f secrets.Fetch) (string, string) {
	cfg := f.Config
	switch {
	case strings.TrimSpace(f.Env[s.TokenEnv(cfg)]) == "":
		return "Needs an access token", "No access token is kept in " + s.WrittenTokenEnv(cfg) + "."
	case s.Unconfigured(cfg) != "":
		return "Needs a project", "No Bitwarden project is chosen."
	case !cfg.GetBool(bitwardenconfig.AutoInstall) && s.Find(ctx, cfg, false) == "":
		return "Needs bws", "bws is not installed, and Autoinstall is off. Install it in /programs."
	}
	return "", ""
}

// Variable holding the access token for the profile
func (s *Store) TokenEnv(cfg *config.Config) string {
	return s.Host().TokenEnv(cfg, s.Spec())
}

// Variable holding the access token for the profile as its setting is written, every ${NAME} kept: what a person is shown of it
func (s *Store) WrittenTokenEnv(cfg *config.Config) string {
	return s.Host().WrittenTokenEnv(cfg, s.Spec())
}

func (s *Store) Fetch(ctx context.Context, f secrets.Fetch) secrets.Result {
	cfg := f.Config
	tokenEnv := s.WrittenTokenEnv(cfg)
	token := strings.TrimSpace(f.Env[s.TokenEnv(cfg)])
	if token == "" {
		return secrets.Failed(fmt.Sprintf("Bitwarden is on, but %s, the variable for its access token, is not set.", tokenEnv), secrets.NotConfigured)
	}
	if missing := s.Unconfigured(cfg); missing != "" {
		return secrets.Failed("Bitwarden is on, but no project is chosen.", secrets.NotConfigured)
	}
	project := strings.TrimSpace(cfg.GetString(bitwardenconfig.ProjectID))
	binary := s.Find(ctx, cfg, cfg.GetBool(bitwardenconfig.AutoInstall))
	if binary == "" {
		return secrets.Failed("bws is not installed, and Autoinstall of Bitwarden is off. Install it in /programs.", secrets.BinaryMissing)
	}
	got, warnings, err := s.Pull(ctx, cfg, Pull{Token: token, Project: project, Server: strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL)),
		Binary: binary, Dir: cfg.ProfileDir(cfg.Profile()), TTL: cfg.GetDuration(bitwardenconfig.CacheTTL), Cache: !f.Fresh,
		Encrypted: cfg.GetBool(bitwardenconfig.EncryptedOn), MaxStale: cfg.GetDuration(bitwardenconfig.EncryptedStale), Env: f.Env})
	if err != nil {
		result := secrets.Failed(err.Error(), secrets.Classify(err.Error(), rules))
		result.Binary = binary
		if result.Kind == secrets.AuthFailed {
			result.Error = fmt.Sprintf("Bitwarden refused the access token in %s, which may be revoked, expired or for another region. Bitwarden said: %s",
				tokenEnv, strs.Sentence(err.Error()))
		}
		return result
	}
	return secrets.Result{Secrets: got, Warnings: warnings, Binary: binary}
}
