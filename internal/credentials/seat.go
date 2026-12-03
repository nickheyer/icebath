package credentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path/filepath"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Accounts a session is on, one for each provider its requests went to, its main model's, a fallback's, a mixture's or a helper's, by the
// account's name: the empty name for the credential outside the accounts. A session is on no account of a provider before its first
// request there. An account stays the session's until it runs out, is refused, or the person picks another, also after the session is
// run again in another process, as its record keeps every one. "Take turns" counts the sessions on an account by these
type Seat struct {
	mu sync.Mutex
	// One move at a time, the record written before the seat says the new account, so the record never names an account the seat does not
	// hold; reads take mu alone and never wait on the record
	moving sync.Mutex
	// Session the seat is of
	session string
	// Account on each provider, by provider id
	accounts map[string]string
	// Keeps the accounts the session is on on its record, the whole set; nil for a seat nobody keeps
	keep func(accounts map[string]string) error
}

// Seat of the session on the accounts its record names by provider id, none for none yet, kept on its record through keep
func NewSeat(session string, accounts map[string]string, keep func(accounts map[string]string) error) *Seat {
	return &Seat{session: session, accounts: maps.Clone(accounts), keep: keep}
}

// Accounts the seat holds, by provider id
func (s *Seat) Accounts() map[string]string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.accounts)
}

// Account the seat holds on the provider, empty for none or the credential outside the accounts
func (s *Seat) AccountOn(provider string) string {
	held, _ := s.on(provider)
	return held
}

// Session of the seat, empty for none
func (s *Seat) Session() string {
	if s == nil {
		return ""
	}
	return s.session
}

// Account the seat holds on the provider, and whether it holds one there
func (s *Seat) on(provider string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.accounts[provider]
	return held, ok
}

// Moves the seat to the account of the provider, kept on the session's record first when it changed. One move at a time: the record is
// written before the seat says the new account, and a record that could not be written leaves the seat as it was, so the seat and the
// record never name two accounts. Views read the seat meanwhile and never wait on the store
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

// Carries the seat through a provider or an account renamed or removed: the account of a provider removed, or an account removed, is let
// go of, so the next request there chooses again; a renamed one takes its new name. Whether the seat changed, kept on the record first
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

// Keeps the accounts on the record, then has the seat hold them; one move at a time holds moving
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

// Accounts a session is on carried through a provider or an account renamed or removed, and whether they changed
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

// Ongoing sessions of the profile on each account of the provider, by account name, across every process working on the profile: the
// sessions a live process runs, not ended, whose record keeps them on the account of the provider
type Sessions func(ctx context.Context, profile, provider string) (map[string]int, error)

// Hands over what counts the ongoing sessions on each account, which "Take turns" gives a new session the account with the fewest of
func (r *Registry) Counting(count Sessions) {
	if r.pool == nil {
		return
	}
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	r.pool.count = count
}

// Ongoing sessions on each account of the provider, none known when nothing counts them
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

// Lock under which a new account of the provider is chosen for a session and kept, so two sessions choosing at once see each other: in
// this process always, and across the processes of the profile where its accounts take turns, which a count of the sessions on each
// decides; the releaser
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
	// A request stopped while another session chooses stops waiting
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	free := func() { <-lock }
	if !instance.Rotate || p.config == nil || profile == "" {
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
