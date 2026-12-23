package credentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path/filepath"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Seat pins a session to one account per provider across turns and process restarts until rotation or manual change.
type Seat struct {
	mu sync.Mutex
	// Serializes seat updates so persistence completes before in-memory state updates.
	moving sync.Mutex
	// Session ID owning this seat.
	session string
	// Selected account name per provider ID ("" for outside credential).
	accounts map[string]string
	// Persists the full provider->account map for the session, or nil for ephemeral seats.
	keep func(accounts map[string]string) error
}

// NewSeat constructs a Seat initialized with accounts and persisted via keep.
func NewSeat(session string, accounts map[string]string, keep func(accounts map[string]string) error) *Seat {
	return &Seat{session: session, accounts: maps.Clone(accounts), keep: keep}
}

// Accounts returns a copy of the seat's provider-to-account map.
func (s *Seat) Accounts() map[string]string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.accounts)
}

// AccountOn returns the account name held for provider, or "" if unset or outside.
func (s *Seat) AccountOn(provider string) string {
	held, _ := s.on(provider)
	return held
}

// Session returns the session ID associated with the seat.
func (s *Seat) Session() string {
	if s == nil {
		return ""
	}
	return s.session
}

// on returns the account name held for provider and whether an entry exists.
func (s *Seat) on(provider string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.accounts[provider]
	return held, ok
}

// move updates the seat's account for provider, persisting via keep before updating memory.
func (s *Seat) move(provider, account string) error {
	if s == nil {
		return nil
	}
	s.moving.Lock()
	defer s.moving.Unlock()
	s.mu.Lock()
	held, ok := s.accounts[provider]
	next := maps.Clone(s.accounts)
	s.mu.Unlock()
	if ok && held == account {
		return nil
	}
	if next == nil {
		next = map[string]string{}
	}
	next[provider] = account
	return s.set(next)
}

// Follow updates the seat when a provider or account is renamed or removed, persisting changes first.
func (s *Seat) Follow(change provider.Change) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.moving.Lock()
	defer s.moving.Unlock()
	next, changed := CarriedSeats(s.Accounts(), change)
	if !changed {
		return false, nil
	}
	return true, s.set(next)
}

// set persists accounts via keep before replacing s.accounts. Caller must hold s.moving.
func (s *Seat) set(accounts map[string]string) error {
	if s.keep != nil {
		if err := s.keep(maps.Clone(accounts)); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.accounts = accounts
	s.mu.Unlock()
	return nil
}

// CarriedSeats applies a provider or account rename/removal to accounts and reports whether it changed.
func CarriedSeats(accounts map[string]string, change provider.Change) (map[string]string, bool) {
	held, ok := accounts[change.Provider]
	if !ok {
		return accounts, false
	}
	next := maps.Clone(accounts)
	switch {
	case change.Account == "" && change.To == "":
		delete(next, change.Provider)
	case change.Account == "":
		delete(next, change.Provider)
		next[change.To] = held
	case held != change.Account:
		return accounts, false
	case change.To == "":
		delete(next, change.Provider)
	default:
		next[change.Provider] = change.To
	}
	return next, true
}

// Sessions returns active session counts per account for a profile and provider across processes.
type Sessions func(ctx context.Context, profile, provider string) (map[string]int, error)

// Counting sets the callback used to count active sessions per account for load balancing.
func (r *Registry) Counting(count Sessions) {
	if r.pool == nil {
		return
	}
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	r.pool.count = count
}

// seated returns active session counts per account, or nil if unavailable.
func (p *pool) seated(ctx context.Context, profile, provider string) map[string]int {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	count := p.count
	p.mu.Unlock()
	if count == nil {
		return nil
	}
	counts, err := count(ctx, profile, provider)
	if err != nil {
		return nil
	}
	return counts
}

// choosing acquires the seat-selection lock for instance (in-process and cross-process when rotating).
func (p *pool) choosing(ctx context.Context, instance provider.Instance) (func(), error) {
	if p == nil {
		return func() {}, nil
	}
	profile := instance.Settings.Profile()
	key := profile + "\x00" + instance.ID
	p.mu.Lock()
	lock, ok := p.picking[key]
	if !ok {
		lock = make(chan struct{}, 1)
		p.picking[key] = lock
	}
	p.mu.Unlock()
	// Abort wait if the caller's context is canceled.
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	free := func() { <-lock }
	if !turns(instance) || p.config == nil || profile == "" {
		return free, nil
	}
	sum := sha256.Sum256([]byte(key))
	unlock, err := fsx.Lock(ctx, filepath.Join(p.config.ProfileDir(profile), "locks", "seats", hex.EncodeToString(sum[:8])+".lock"), renewWait)
	if err != nil {
		free()
		return nil, err
	}
	return func() { unlock(); free() }, nil
}
