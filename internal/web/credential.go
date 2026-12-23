package web

import (
	"context"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Credential reads an active credential of kind, adopting or renewing when needed.
func Credential(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string) (credentials.Credential, bool) {
	return CredentialAuth(ctx, providers, creds, cfg, kind, "")
}

// CredentialAuth reads an active credential of kind matching auth (or any auth when empty).
func CredentialAuth(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string, auth provider.AuthKind) (credentials.Credential, bool) {
	route, ok := creds.KindAuth(ctx, providers, cfg, kind, auth)
	if !ok {
		return credentials.Credential{}, false
	}
	return carried(providers, creds, cfg, kind, route)
}

// ViewCredential reads a stored or detected credential of kind without renewing or mutating state.
func ViewCredential(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string) (credentials.Credential, bool) {
	return ViewCredentialAuth(providers, creds, cfg, kind, "")
}

// ViewCredentialAuth reads a stored or detected credential matching auth without renewing or mutating state.
func ViewCredentialAuth(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string, auth provider.AuthKind) (credentials.Credential, bool) {
	if route, ok := creds.KindViewAuth(providers, cfg, kind, auth); ok {
		return carried(providers, creds, cfg, kind, route)
	}
	if _, ok := providers.First(cfg, kind); ok {
		return credentials.Credential{}, false
	}
	spec, ok := providers.Spec(kind)
	if !ok || spec.Hidden {
		return credentials.Credential{}, false
	}
	credential, ok := creds.Detect(cfg, spec)
	if !ok || strings.TrimSpace(credential.APIKey) == "" {
		return credentials.Credential{}, false
	}
	if auth != "" && credential.Auth != auth && !(credential.Auth == "" && spec.Auth == auth) {
		return credentials.Credential{}, false
	}
	return credential, true
}

// carried resolves the stored credential for route's provider and applies the outgoing API key.
func carried(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string, route provider.Route) (credentials.Credential, bool) {
	instance, ok := providers.Instance(cfg, route.Provider)
	if !ok {
		instance, ok = providers.First(cfg, kind)
		if !ok {
			return credentials.Credential{}, false
		}
	}
	credential, ok := creds.Credential(creds.Carried(instance, route))
	credential.APIKey = route.APIKey
	return credential, ok && strings.TrimSpace(credential.APIKey) != ""
}

// RenewBorrowed refreshes the profile's sign-in for kind after a request with its borrowed credential was rejected.
func RenewBorrowed(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string) error {
	route, ok := creds.KindViewAuth(providers, cfg, kind, provider.AuthOAuth)
	if !ok {
		route, ok = creds.KindAuth(ctx, providers, cfg, kind, provider.AuthOAuth)
		if !ok {
			return credentials.ErrNotRenewable
		}
	}
	instance, ok := providers.Instance(cfg, route.Provider)
	if !ok {
		instance, ok = providers.First(cfg, kind)
		if !ok {
			return credentials.ErrNotRenewable
		}
	}
	return creds.Refresh(ctx, creds.Carried(instance, route), true)
}

// Bearer is a credential borrowed from a provider kind, with the address it may be sent to.
type Bearer struct {
	Key     string
	BaseURL string
	// Shown is the address with env variable placeholders preserved for logs and notices.
	Shown  string
	Source string
	OAuth  bool
}

// Borrow returns the credential of kind and the address it may be sent to, renewing a sign-in when needed. A sign-in comes first unless
// preferKey asks for an API key first.
func Borrow(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string,
	preferKey bool) (Bearer, bool) {
	return borrow(providers, cfg, kind, preferKey, func(auth provider.AuthKind) (credentials.Credential, bool) {
		return CredentialAuth(ctx, providers, creds, cfg, kind, auth)
	})
}

// ViewBorrowed returns the credential of kind and the address it may be sent to without renewing or mutating state.
func ViewBorrowed(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string, preferKey bool) (Bearer, bool) {
	return borrow(providers, cfg, kind, preferKey, func(auth provider.AuthKind) (credentials.Credential, bool) {
		return ViewCredentialAuth(providers, creds, cfg, kind, auth)
	})
}

// borrow tries the sign-in and the API key of kind in the order preferKey picks.
func borrow(providers *provider.Registry, cfg *config.Config, kind string, preferKey bool,
	byAuth func(provider.AuthKind) (credentials.Credential, bool)) (Bearer, bool) {
	order := []provider.AuthKind{provider.AuthOAuth, provider.AuthAPIKey}
	if preferKey {
		order = []provider.AuthKind{provider.AuthAPIKey, provider.AuthOAuth}
	}
	for _, auth := range order {
		if credential, ok := byAuth(auth); ok {
			return bearer(providers, cfg, kind, credential), true
		}
	}
	return Bearer{}, false
}

// bearer pairs credential with the address the Lending of kind allows: the credential's own address when it lies inside the lending
// domain, else the kind's base URL, and an override variable's address over either when it lies inside the domain too.
func bearer(providers *provider.Registry, cfg *config.Config, kind string, credential credentials.Credential) Bearer {
	spec, _ := providers.Spec(kind)
	lending := provider.Lending{}
	if spec.Lending != nil {
		lending = *spec.Lending
	}
	inside := func(raw string) bool {
		u, err := url.Parse(raw)
		return err == nil && u.Scheme == "https" && lending.Domain != "" && httpx.BaseHostMatches(raw, lending.Domain)
	}
	base := strings.TrimRight(strings.TrimSpace(credential.BaseURL), "/")
	shown := credential.Address.Put(base)
	if base == "" || !inside(base) {
		base = strings.TrimRight(spec.BaseURL, "/")
		shown = base
	}
	for _, name := range lending.Overrides {
		if value := strings.TrimRight(strings.TrimSpace(cfg.Getenv(name)), "/"); value != "" {
			if inside(value) {
				base, shown = value, value
			}
			break
		}
	}
	return Bearer{Key: strings.TrimSpace(credential.APIKey), BaseURL: base, Shown: shown, Source: kind, OAuth: credential.Auth == provider.AuthOAuth}
}
