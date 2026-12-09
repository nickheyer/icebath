package credentials

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File in each profile's state folder that keeps what icebath learns of the profile's accounts as requests go out
const ledgerFile = "accounts.json"

// What icebath learned of the accounts of one profile, by "<provider id>/<account name>"
type ledger struct {
	Accounts map[string]Status `json:"accounts,omitempty"`
}

// What icebath learned of one account
type Status struct {
	// Exhausted while it waits out a limit, Dead once its credential was refused for good, empty while nothing stands against it
	State   string    `json:"state,omitempty"`
	At      time.Time `json:"at,omitzero"`
	Code    int       `json:"code,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Message string    `json:"message,omitempty"`
	// When the limit lifts, zero when the provider didn't say
	Resets time.Time `json:"resets,omitzero"`
	// Models the account may not use until the time each gives, its other models unaffected
	Cooldowns map[string]time.Time `json:"cooldowns,omitempty"`
	// HTTP status of the refusal that set each model of Cooldowns aside: 429 for a limit, another for a plan that leaves the model out
	Causes map[string]int `json:"causes,omitempty"`
	// When a session last took the account
	Used time.Time `json:"used,omitzero"`
	// Fingerprint of the credential a refusal for good was seen on, so a new sign-in or key of the account is not held to it
	Seen string `json:"seen,omitempty"`
}

// Clears what stands against the account as a whole: its limit or the refusal for good of its credential. Its held back models and when
// a session last took it stay
func (s *Status) clear() {
	s.State, s.At, s.Code, s.Reason, s.Message, s.Resets, s.Seen = "", time.Time{}, 0, "", "", time.Time{}, ""
}

// Key of an account in the ledger
func ledgerKey(provider, account string) string {
	return provider + "/" + account
}

// Ledger as last read from its file, with the version of the file it was read from and whether it was settled then (fsx.Settled)
type keptLedger struct {
	version string
	settled bool
	value   ledger
}

// Ledgers read so far, by the path of their file
type ledgers struct {
	mu   sync.Mutex
	kept map[string]keptLedger
}

// Path of the ledger of the profile. Empty while the pool keeps no settings or for a profile of no name
func (p *pool) ledgerPath(profile string) string {
	if p == nil || p.config == nil || profile == "" {
		return ""
	}
	return filepath.Join(p.config.ProfileDir(profile), "state", ledgerFile)
}

// Ledger of the profile as its file holds it now, read again only when the file changed, or while it had changed too lately when last read
// for its version to tell a later write: two writes within one tick of the file's times can leave the same version, a new file taking the
// number of the one it replaced
func (p *pool) ledger(profile string) ledger {
	path := p.ledgerPath(profile)
	if path == "" {
		return ledger{}
	}
	version, settled := fsx.Settled(path)
	p.ledgers.mu.Lock()
	kept, ok := p.ledgers.kept[path]
	p.ledgers.mu.Unlock()
	if ok && kept.settled && kept.version == version {
		return kept.value
	}
	value, err := fsx.ReadJSON[ledger](path)
	if err != nil {
		log.Warn().Str("path", path).Err(err).Msg("The account states could not be read")
	}
	p.ledgers.mu.Lock()
	defer p.ledgers.mu.Unlock()
	if p.ledgers.kept == nil {
		p.ledgers.kept = map[string]keptLedger{}
	}
	p.ledgers.kept[path] = keptLedger{version: version, settled: settled, value: value}
	return value
}

// Changes the ledger of the profile under its lock, the edit given the ledger as the file holds it at that moment
func (p *pool) changeLedger(profile string, edit func(l *ledger)) error {
	if p == nil || p.config == nil {
		return nil
	}
	if profile == "" {
		return errors.New("The account has no profile, so its usage record is not saved.")
	}
	path := p.ledgerPath(profile)
	return fsx.UpdateJSON(path, 0o600, func(l *ledger) error {
		if l.Accounts == nil {
			l.Accounts = map[string]Status{}
		}
		edit(l)
		return nil
	})
}

// Status of the account as the ledger of its profile holds it. None for the credential outside the accounts
func (r *Registry) Status(account Account) Status {
	if account.Name == "" || r.pool == nil {
		return Status{}
	}
	status := r.pool.ledger(account.Fields.Profile()).Accounts[ledgerKey(account.Provider.ID, account.Name)]
	// The maps are the reader's own, so no change to them reaches the ledger every reader shares
	status.Cooldowns, status.Causes = maps.Clone(status.Cooldowns), maps.Clone(status.Causes)
	if status.Cooldowns == nil {
		status.Cooldowns = map[string]time.Time{}
	}
	return status
}

// Changes the status of the account under the lock of its ledger, the edit given the status as the file holds it at that moment; the
// passed cooldowns and refused speeds are dropped, and an account with nothing left to keep leaves the ledger
func (r *Registry) save(account Account, edit func(status *Status)) error {
	if account.Name == "" {
		return nil
	}
	return r.saveKey(account.Fields.Profile(), ledgerKey(account.Provider.ID, account.Name), edit)
}

// Changes the status kept under the key of the profile's ledger as save does
func (r *Registry) saveKey(profile, key string, edit func(status *Status)) error {
	if r.pool == nil {
		return nil
	}
	return r.pool.changeLedger(profile, func(l *ledger) {
		status := l.Accounts[key]
		if status.Cooldowns == nil {
			status.Cooldowns = map[string]time.Time{}
		}
		edit(&status)
		now := time.Now()
		for model, until := range status.Cooldowns {
			if !now.Before(until) {
				delete(status.Cooldowns, model)
			}
		}
		for model := range status.Causes {
			if _, held := status.Cooldowns[model]; !held {
				delete(status.Causes, model)
			}
		}
		if len(status.Cooldowns) == 0 {
			status.Cooldowns = nil
		}
		if len(status.Causes) == 0 {
			status.Causes = nil
		}
		if status.State == "" && status.Cooldowns == nil && status.Used.IsZero() {
			delete(l.Accounts, key)
			return
		}
		l.Accounts[key] = status
	})
}

// Clears what stands against the account: its limit and its held back models. Whether there was any
func (r *Registry) Reset(account Account) (bool, error) {
	status := r.Status(account)
	if status.State == "" && len(status.Cooldowns) == 0 {
		return false, nil
	}
	return true, r.save(account, func(status *Status) {
		status.clear()
		status.Cooldowns, status.Causes = nil, nil
	})
}

// Carries the ledger along a change of a provider or an account: the statuses of one removed go, those of one renamed move to its new name
func (c *Credentials) Follow(_ context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	err := c.pool.changeLedger(cfg.Profile(), func(l *ledger) {
		for _, key := range slices.Sorted(maps.Keys(l.Accounts)) {
			providerID, account, _ := strings.Cut(key, "/")
			if providerID != change.Provider || change.Account != "" && account != change.Account {
				continue
			}
			status := l.Accounts[key]
			delete(l.Accounts, key)
			switch {
			case change.To == "":
			case change.Account == "":
				l.Accounts[ledgerKey(change.To, account)] = status
			default:
				l.Accounts[ledgerKey(providerID, change.To)] = status
			}
		}
	})
	return nil, err
}
