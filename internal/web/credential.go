package web

import (
	"context"
	"net/url"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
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

// Credential of the account the route of the profile's provider of the kind carries, with the key the route goes out with
func carried(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string, route provider.Route) (credentials.Credential, bool) {
	instance, ok := providers.Instance(cfg, route.Provider)
	if !ok {
		instance, ok = providers.First(cfg, kind)
		if !ok {
			return credentials.Credential{}, false
		}
	}
	credential, ok := creds.Credential(credentials.Carried(instance, route))
	credential.APIKey = route.APIKey
	return credential, ok && strings.TrimSpace(credential.APIKey) != ""
}

// RenewXAI renews the profile's xAI sign-in now, after xAI refused a call made with it.
func RenewXAI(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config) error {
	route, ok := creds.KindViewAuth(providers, cfg, XAIOAuth, provider.AuthOAuth)
	if !ok {
		route, ok = creds.KindAuth(ctx, providers, cfg, XAIOAuth, provider.AuthOAuth)
		if !ok {
			return credentials.ErrNotRenewable
		}
	}
	instance, ok := providers.Instance(cfg, route.Provider)
	if !ok {
		instance, ok = providers.First(cfg, XAIOAuth)
		if !ok {
			return credentials.ErrNotRenewable
		}
	}
	return creds.Refresh(ctx, credentials.Carried(instance, route), true)
}

// Address of direct calls to xAI
const xaiBase = "https://api.x.ai/v1"

// Provider kind name for xAI (both API key and OAuth account modes live under xai).
const (
	xaiKey   = "xai"
	XAIOAuth = "xai"
)

// Bearer of a direct call to xAI and the address it goes to.
type XAI struct {
	Key     string
	BaseURL string
	// Shown is the address with env variable placeholders preserved for logs and notices.
	Shown  string
	Source string
	OAuth  bool
}

// Bearer of direct calls to xAI under the context given.
func XAIBearer(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, preferKey bool) (XAI, bool) {
	return selectXAIBearer(cfg, preferKey, func(auth provider.AuthKind) (credentials.Credential, bool) {
		return CredentialAuth(ctx, providers, creds, cfg, xaiKey, auth)
	})
}

// Bearer of direct calls to xAI without renewing or mutating state.
func ViewXAIBearer(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, preferKey bool) (XAI, bool) {
	return selectXAIBearer(cfg, preferKey, func(auth provider.AuthKind) (credentials.Credential, bool) {
		return ViewCredentialAuth(providers, creds, cfg, xaiKey, auth)
	})
}

func selectXAIBearer(cfg *config.Config, preferKey bool, byAuth func(provider.AuthKind) (credentials.Credential, bool)) (XAI, bool) {
	order := []provider.AuthKind{provider.AuthOAuth, provider.AuthAPIKey}
	if preferKey {
		order = []provider.AuthKind{provider.AuthAPIKey, provider.AuthOAuth}
	}
	for _, auth := range order {
		if bearer, ok := buildXAIBearer(cfg, byAuth, auth); ok {
			return bearer, true
		}
	}
	return XAI{}, false
}

// XAIBearerFrom selects the xAI credential and origin-safe base URL.
func XAIBearerFrom(cfg *config.Config, _ bool, find func(kind string) (credentials.Credential, bool)) (XAI, bool) {
	return buildXAIBearer(cfg, func(provider.AuthKind) (credentials.Credential, bool) {
		return find(xaiKey)
	}, "")
}

func buildXAIBearer[K any](cfg *config.Config, find func(K) (credentials.Credential, bool), arg K) (XAI, bool) {
	credential, ok := find(arg)
	if !ok {
		return XAI{}, false
	}
	base := strings.TrimRight(strings.TrimSpace(credential.BaseURL), "/")
	shown := credential.Address.Put(base)
	if base == "" || !xaiOrigin(base) {
		base, shown = xaiBase, xaiBase
	}
	if override := xaiOverride(cfg); override != "" && xaiOrigin(override) {
		base, shown = override, override
	}
	return XAI{
		Key:     strings.TrimSpace(credential.APIKey),
		BaseURL: base,
		Shown:   shown,
		Source:  xaiKey,
		OAuth:   credential.Auth == provider.AuthOAuth,
	}, true
}

// Address set in the environment for direct calls to xAI, empty when none is
func xaiOverride(cfg *config.Config) string {
	for _, name := range []string{"ICEBATH_XAI_BASE_URL", "XAI_BASE_URL"} {
		if value := strings.TrimRight(strings.TrimSpace(cfg.Getenv(name)), "/"); value != "" {
			return value
		}
	}
	return ""
}

// Whether an address is HTTPS on x.ai or a subdomain of it
func xaiOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (host == "x.ai" || strings.HasSuffix(host, ".x.ai"))
}
