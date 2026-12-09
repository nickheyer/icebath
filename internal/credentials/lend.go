package credentials

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Hands the credentials the providers of every profile, which a provider of a named profile with no accounts of its own borrows the
// default profile's accounts through
func (c *Credentials) Lend(providers *provider.Registry) {
	c.pool.providers = providers
}

// The provider of the default profile whose accounts the provider of a named profile uses: same id, same kind, accounts of its own, and
// not a kind that runs a program. false for a provider of the default profile, one with accounts, or one with nothing to borrow
func (r *Registry) Lender(instance provider.Instance) (provider.Instance, bool) {
	p := r.pool
	if p == nil {
		p = r.root().pool
	}
	if p == nil || p.providers == nil {
		return provider.Instance{}, false
	}
	return lenderOf(p.providers, instance)
}

// The provider of the default profile that lends the provider its accounts, read through the providers given. A borrowed key goes only to
// the address the default profile sends it to, so a provider of the named profile at another address borrows nothing
func lenderOf(providers *provider.Registry, instance provider.Instance) (provider.Instance, bool) {
	cfg := instance.Settings.Config()
	if cfg == nil || !instance.Known || len(instance.Accounts) > 0 || runsProgram(providers, instance) {
		return provider.Instance{}, false
	}
	if name := cfg.Profile(); name == "" || name == profile.Default {
		return provider.Instance{}, false
	}
	lender, ok := providers.Instance(cfg.In(profile.Default), instance.ID)
	if !ok || lender.Spec.Name != instance.Spec.Name || len(lender.Accounts) == 0 || runsProgram(providers, lender) {
		return provider.Instance{}, false
	}
	at, there := strings.TrimSpace(instance.Spec.BaseURL), strings.TrimSpace(lender.Spec.BaseURL)
	if at != there && !httpx.SameBaseOrigin(there, at) {
		return provider.Instance{}, false
	}
	return lender, true
}

// Whether the provider is of a kind that runs a program, whose sign-in is that program's own in each profile and is never lent
func runsProgram(providers *provider.Registry, instance provider.Instance) bool {
	if instance.Spec.Mode == provider.ModeACP {
		return true
	}
	kind, ok := providers.Spec(instance.Spec.Name)
	return ok && kind.Mode == provider.ModeACP
}
