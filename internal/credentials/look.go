package credentials

import (
	"context"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Look caches registrant lookups and failure reasons for a single read-only inspection pass without renewing or writing state.
type Look struct {
	registry *Registry
}

// Look creates a read-only snapshot wrapper over the registry for one inspection pass.
func (r *Registry) Look() *Look {
	return &Look{registry: &Registry{registrants: []Registrant{&looked{of: r, found: map[lookKey]lookFound{}, reasons: map[lookKey]lookReason{}}},
		pool: r.pool}}
}

// looked memoizes registrant Credential and Why lookups within a Look pass.
type looked struct {
	of      *Registry
	mu      sync.Mutex
	found   map[lookKey]lookFound
	reasons map[lookKey]lookReason
}

// lookKey identifies an account within a Look cache.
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

// Credential returns the resolved credential for account.
func (l *Look) Credential(account Account) (Credential, bool) {
	return l.registry.Credential(account)
}

// View inspects how a request to instance for model would be routed.
func (l *Look) View(instance provider.Instance, model, held string, wires map[provider.APIMode]provider.Factory) (Viewed, error) {
	return l.registry.View(instance, model, held, wires)
}

// State returns the account's current status label and cooldown reset time.
func (l *Look) State(account Account) (string, time.Time) {
	return l.registry.State(account)
}

// Status returns the persisted ledger Status for account.
func (l *Look) Status(account Account) Status {
	return l.registry.Status(account)
}

// Missing returns why account does not have a usable credential.
func (l *Look) Missing(account Account) string {
	return l.registry.Missing(account)
}

// Report returns additional registrant details for account.
func (l *Look) Report(ctx context.Context, account Account) ([]Detail, bool) {
	return l.registry.Report(ctx, account)
}
