package signins

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// signer attaches a profile's provider account credential to the requests extensions make to that provider.
type signer struct {
	accounts  *credentials.Registry
	providers *provider.Registry
}

func (signer) Runtimes() []extensions.Runtime { return nil }
func (signer) Kinds() []extensions.Kind       { return nil }

// Sign returns the headers carrying the credential of the profile's own provider account of kind, renewed through the account's locked
// path, and the origin of the account's base address as the only place it may be sent. Only an account the profile already holds signs: a
// credential detected elsewhere on this computer is never adopted for an extension. A route whose base address the user pointed elsewhere
// still sends only there, never to another host.
func (s signer) Sign(ctx context.Context, cfg *config.Config, kind string) (map[string]string, []string, error) {
	instance, ok := s.providers.First(cfg, kind)
	if !ok {
		return nil, nil, fmt.Errorf("Not signed in to %s in this profile. Sign in to it, then try again.", kind)
	}
	route, err := s.accounts.Route(ctx, instance, "", nil)
	if err != nil {
		return nil, nil, fmt.Errorf("The %s sign-in in this profile cannot be used right now. Sign in again, then try again.", kind)
	}
	key, err := route.Key(ctx)
	if err != nil || strings.TrimSpace(key) == "" {
		return nil, nil, fmt.Errorf("The %s sign-in in this profile has no usable credential. Sign in again, then try again.", kind)
	}
	base, err := url.Parse(route.BaseURL)
	if err != nil || !base.IsAbs() || base.Hostname() == "" {
		return nil, nil, fmt.Errorf("The %s account has no base address to send requests to.", kind)
	}
	port := base.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[base.Scheme]
	}
	headers := maps.Clone(route.Headers)
	if headers == nil {
		headers = map[string]string{}
	}
	maps.Copy(headers, route.KeyForm().Headers(key))
	return headers, []string{strings.ToLower(base.Scheme) + "://" + strings.ToLower(base.Hostname()) + ":" + port}, nil
}

// OwnsVariable reports whether name is a variable a model provider reads its key or address from, so an extension's OAuth client can
// never name it and have icebath send that secret to a token endpoint the extension chose.
func (s signer) OwnsVariable(_ *config.Config, name string) bool {
	for _, spec := range s.providers.Specs() {
		if slices.ContainsFunc(append(slices.Clone(spec.KeyEnv), spec.BaseURLEnv), func(owned string) bool {
			return owned != "" && strings.EqualFold(owned, name)
		}) {
			return true
		}
	}
	return false
}
