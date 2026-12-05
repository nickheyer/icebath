package web

import (
	"context"
	"net/url"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Credential of a kind of model provider for a web backend or tool, for a call about to go out under the context given: from the provider
// of that kind the profile has, the account its choice gives with its sign-in renewed when due. A key of the kind found in the profile's
// environment or another program adds the provider to the profile the first time it is needed
func Credential(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string) (credentials.Credential, bool) {
	route, ok := creds.Kind(ctx, providers, cfg, kind)
	if !ok {
		return credentials.Credential{}, false
	}
	return carried(providers, creds, cfg, kind, route)
}

// Credential of a kind as Credential gives it, for a page or a standing that shows whether a backend, tool or service can be used rather
// than a call about to go out: read as it is kept, nothing renewed or added. A key found where Credential would add the provider from
// counts
func ViewCredential(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string) (credentials.Credential, bool) {
	if route, ok := creds.KindView(providers, cfg, kind); ok {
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
	return credential, ok && strings.TrimSpace(credential.APIKey) != ""
}

// Credential of the account the route of the profile's provider of the kind carries, with the key the route goes out with
func carried(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, kind string, route provider.Route) (credentials.Credential, bool) {
	instance, ok := providers.First(cfg, kind)
	if !ok {
		return credentials.Credential{}, false
	}
	credential, ok := creds.Credential(credentials.Carried(instance, route))
	credential.APIKey = route.APIKey
	return credential, ok && strings.TrimSpace(credential.APIKey) != ""
}

// RenewXAI renews the profile's xAI sign-in now, after xAI refused a call made with it.
func RenewXAI(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config) error {
	instance, ok := providers.First(cfg, XAIOAuth)
	if !ok {
		return credentials.ErrNotRenewable
	}
	route, err := creds.Route(ctx, instance, "", nil)
	if err != nil {
		return err
	}
	return creds.Refresh(ctx, credentials.Carried(instance, route), true)
}

// Address of direct calls to xAI
const xaiBase = "https://api.x.ai/v1"

// Provider kinds of an xAI API key and of an xAI sign-in
const (
	xaiKey   = "xai"
	XAIOAuth = "xai-oauth"
)

// Bearer of a direct call to xAI and the address it goes to
type XAI struct {
	Key     string
	BaseURL string
	// The address as the provider's setting writes it, every ${NAME} kept: what a message or a log names
	Shown string
	// Provider kind the bearer comes from, xai or XAIOAuth
	Source string
}

// Bearer of direct calls to xAI under the context given: the API key first when preferred, otherwise the xAI sign-in first, the sign-in
// renewed when due. An address set in ICEBATH_XAI_BASE_URL or XAI_BASE_URL is used only over HTTPS on x.ai, so the bearer never leaves xAI
func XAIBearer(ctx context.Context, providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, preferKey bool) (XAI, bool) {
	return XAIBearerFrom(cfg, preferKey, func(kind string) (credentials.Credential, bool) { return Credential(ctx, providers, creds, cfg, kind) })
}

// Bearer of direct calls to xAI as XAIBearer gives it, for a page or a standing that shows whether xAI can be used rather than a call about
// to go out: the credential of each kind read as ViewCredential reads it
func ViewXAIBearer(providers *provider.Registry, creds *credentials.Registry, cfg *config.Config, preferKey bool) (XAI, bool) {
	return XAIBearerFrom(cfg, preferKey, func(kind string) (credentials.Credential, bool) {
		return ViewCredential(providers, creds, cfg, kind)
	})
}

// Bearer of direct calls to xAI as XAIBearer chooses it and the address it goes to, the credential of each kind found by the way given
func XAIBearerFrom(cfg *config.Config, preferKey bool, find func(kind string) (credentials.Credential, bool)) (XAI, bool) {
	kinds := []string{XAIOAuth, xaiKey}
	if preferKey {
		kinds = []string{xaiKey, XAIOAuth}
	}
	for _, kind := range kinds {
		credential, ok := find(kind)
		if !ok {
			continue
		}
		base := strings.TrimRight(strings.TrimSpace(credential.BaseURL), "/")
		shown := credential.Address.Put(base)
		if base == "" || !xaiOrigin(base) {
			base, shown = xaiBase, xaiBase
		}
		if override := xaiOverride(cfg); override != "" && xaiOrigin(override) {
			base, shown = override, override
		}
		return XAI{Key: strings.TrimSpace(credential.APIKey), BaseURL: base, Shown: shown, Source: kind}, true
	}
	return XAI{}, false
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
