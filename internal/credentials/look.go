package credentials

import (
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// One look at the credentials of providers, for a page or an answer that tells of many accounts at once and asks after the same account
// more than once: what the registrants find for each account, and why they find none, is asked of them once for the look. It reads as the
// registry reads, nothing renewed, probed or written, and is made for one call and dropped with it, so it holds no credential longer than
// the call does
type Look struct {
	registry *Registry
}

// Look at the credentials of the registry, for one call
func (r *Registry) Look() *Look {
	return &Look{registry: &Registry{registrants: []Registrant{&looked{of: r, found: map[lookKey]lookFound{}, reasons: map[lookKey]lookReason{}}},
		pool: r.pool}}
}

// What a look asks of the registry it looks at, and what it already learned for each account
type looked struct {
	of      *Registry
	mu      sync.Mutex
	found   map[lookKey]lookFound
	reasons map[lookKey]lookReason
}

// Account as the registrants read it: its name, the provider it is of and its kind, the fields it keeps and the settings of its provider
type lookKey struct {
	name, provider, spec string
	fields, settings     config.View
}

type lookFound struct {
	credential Credential
	ok         bool
}

type lookReason struct {
	reason string
	ok     bool
}

func keyOf(account Account) lookKey {
	return lookKey{name: account.Name, provider: account.Provider.ID, spec: account.Spec(), fields: account.Fields, settings: account.Provider.Settings}
}

func (l *looked) Credential(account Account) (Credential, bool) {
	key := keyOf(account)
	l.mu.Lock()
	found, ok := l.found[key]
	l.mu.Unlock()
	if ok {
		return found.credential, found.ok
	}
	credential, has := l.of.Credential(account)
	l.mu.Lock()
	l.found[key] = lookFound{credential, has}
	l.mu.Unlock()
	return credential, has
}

func (l *looked) Why(account Account) (string, bool) {
	key := keyOf(account)
	l.mu.Lock()
	said, ok := l.reasons[key]
	l.mu.Unlock()
	if ok {
		return said.reason, said.ok
	}
	reason, has := l.of.Why(account)
	l.mu.Lock()
	l.reasons[key] = lookReason{reason, has}
	l.mu.Unlock()
	return reason, has
}

func (l *looked) Report(ctx context.Context, account Account) ([]Detail, bool) {
	return l.of.Report(ctx, account)
}

// Credential of the account, as the registry finds it
func (l *Look) Credential(account Account) (Credential, bool) {
	return l.registry.Credential(account)
}

// Whether a request can go to the provider now, with the account and the credential it goes out with, as the registry's Ready says
func (l *Look) Ready(instance provider.Instance, wires map[provider.APIMode]provider.Factory) (Account, Credential, error) {
	return l.registry.Ready(instance, wires)
}

// Route a request for the model would take now, as the registry's Peek reads it
func (l *Look) Peek(instance provider.Instance, model string) (provider.Route, error) {
	return l.registry.Peek(instance, model)
}

// How the account lists, as the registry's State says
func (l *Look) State(account Account) (string, time.Time) {
	return l.registry.State(account)
}

// Why the account has no credential to use now, as the registry's Missing says
func (l *Look) Missing(account Account) string {
	return l.registry.Missing(account)
}

// What the account's registrant says of its sign-in beyond its credential, as the registry's Report says
func (l *Look) Report(ctx context.Context, account Account) ([]Detail, bool) {
	return l.registry.Report(ctx, account)
}
