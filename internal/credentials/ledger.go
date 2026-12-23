package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// ledgerFile stores per-profile account health and cooldown state under the state directory.
const ledgerFile = "accounts.json"

// outsideMark prefixes ledger keys for provider-level credentials outside named accounts.
const outsideMark = "~"

// ledger holds persisted account states for a profile, keyed by "<provider id>/<account name>".
type ledger struct {
	Accounts map[string]Status `json:"accounts,omitempty"`
}

// Status records persisted health, cooldowns, and last-used state for one account.
type Status struct {
	// Exhausted while in cooldown, Dead after permanent auth refusal, or empty when healthy.
	State string    `json:"state,omitempty"`
	At    time.Time `json:"at,omitzero"`
	Code  int       `json:"code,omitempty"`
	// Error code and redacted refusal message.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// Reset time reported by the provider, or zero if unspecified.
	Resets time.Time `json:"resets,omitzero"`
	// Classifier failure reason; Unverified is true for ambiguous billing matches.
	Verdict    provider.Reason `json:"verdict,omitempty"`
	Unverified bool            `json:"unverified,omitempty"`
	// Cooldown kind used to compute duration when Resets is zero.
	Kind string `json:"kind,omitempty"`
	// Consecutive transient cooldown strikes and timestamp of the most recent one.
	Strikes int       `json:"strikes,omitempty"`
	Struck  time.Time `json:"struck,omitzero"`
	// Per-model cooldowns that do not block other models on the account.
	Cooldowns map[string]Cooldown `json:"cooldowns,omitempty"`
	// Timestamp when a session last selected this account.
	Used time.Time `json:"used,omitzero"`
	// Fingerprint of the credential that triggered a permanent refusal, preventing stale bans on new keys.
	Seen string `json:"seen,omitempty"`
}

// clear resets account-wide cooldown or permanent refusal fields while preserving model cooldowns, strike history, and Used.
func (s *Status) clear() {
	s.State, s.At, s.Code, s.Reason, s.Message, s.Resets, s.Seen = "", time.Time{}, 0, "", "", time.Time{}, ""
	s.Verdict, s.Unverified, s.Kind = "", false, ""
}

// ledgerKey formats the ledger map key for a provider and account.
func ledgerKey(provider, account string) string {
	return provider + "/" + account
}

// entry returns the profile and ledger key for account, hashing outside credentials by key and identity.
func (r *Registry) entry(account Account, credential Credential) (string, string, bool) {
	if account.Name != "" {
		return account.Fields.Profile(), ledgerKey(account.Provider.ID, account.Name), true
	}
	if !credential.held() {
		return "", "", false
	}
	sum := sha256.Sum256([]byte(credential.APIKey + "\x00" + credential.Identity))
	return account.Fields.Profile(), ledgerKey(account.Provider.ID, outsideMark+hex.EncodeToString(sum[:8])), true
}

// keptLedger caches a parsed ledger alongside the file version and settled state.
type keptLedger struct {
	version string
	settled bool
	value   ledger
}

// ledgers caches parsed account ledgers keyed by file path.
type ledgers struct {
	mu   sync.Mutex
	kept map[string]keptLedger
}

// ledgerPath returns the path to profile's accounts ledger file, or "" if unavailable.
func (p *pool) ledgerPath(profile string) string {
	if p == nil || p.config == nil || profile == "" {
		return ""
	}
	return filepath.Join(p.config.ProfileDir(profile), "state", ledgerFile)
}

// cloneLedger returns a shallow copy of l with cloned Accounts and Cooldowns maps so callers never share map state.
func cloneLedger(l ledger) ledger {
	if l.Accounts == nil {
		return ledger{}
	}
	copied := make(map[string]Status, len(l.Accounts))
	for k, status := range l.Accounts {
		status.Cooldowns = maps.Clone(status.Cooldowns)
		copied[k] = status
	}
	return ledger{Accounts: copied}
}

// ledger loads profile's account ledger, using the cached copy while the file version is settled and unchanged.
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
		return cloneLedger(kept.value)
	}
	value, err := fsx.ReadJSON[ledger](path)
	if err != nil {
		log.Warn().Str("path", path).Err(err).Msg("Failed to read account ledger")
	}
	value = shown(value, profile)
	if settled {
		p.ledgers.mu.Lock()
		if p.ledgers.kept == nil {
			p.ledgers.kept = map[string]keptLedger{}
		}
		p.ledgers.kept[path] = keptLedger{version: version, settled: true, value: cloneLedger(value)}
		p.ledgers.mu.Unlock()
	}
	return cloneLedger(value)
}

// shown redacts known profile secrets and credential-shaped tokens from ledger messages.
func shown(l ledger, profile string) ledger {
	known := redact.GotOf(profile)
	for key, status := range l.Accounts {
		changed := false
		if status.Message != "" || status.Reason != "" {
			status.Reason, status.Message = Masked(status.Reason, known...), Masked(status.Message, known...)
			changed = true
		}
		if len(status.Cooldowns) > 0 {
			cloned := maps.Clone(status.Cooldowns)
			for model, cooldown := range cloned {
				if cooldown.Message != "" {
					cooldown.Message = Masked(cooldown.Message, known...)
					cloned[model] = cooldown
					changed = true
				}
			}
			status.Cooldowns = cloned
		}
		if changed {
			l.Accounts[key] = status
		}
	}
	return l
}

// changeLedger atomically updates profile's ledger file under an advisory file lock.
func (p *pool) changeLedger(profile string, edit func(l *ledger)) error {
	if p == nil || p.config == nil {
		return nil
	}
	if profile == "" {
		return errors.New("Account does not belong to a profile, so its usage record cannot be saved.")
	}
	path := p.ledgerPath(profile)
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		var l ledger
		if len(bytes.TrimSpace(old)) > 0 {
			if err := json.Unmarshal(old, &l); err != nil {
				// Reset unreadable account state because the ledger only stores transient runtime history.
				log.Warn().Str("path", path).Err(err).Msg("Unreadable account ledger; resetting state")
				l = ledger{}
			}
		}
		if l.Accounts == nil {
			l.Accounts = map[string]Status{}
		}
		edit(&l)
		data, err := json.MarshalIndent(l, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	})
	p.ledgers.mu.Lock()
	delete(p.ledgers.kept, path)
	p.ledgers.mu.Unlock()
	return err
}

// Status returns the redacted ledger Status for account.
func (r *Registry) Status(account Account) Status {
	credential := Credential{}
	if account.Name == "" {
		credential, _ = r.Credential(account)
	}
	return r.statusWith(account, credential)
}

// statusWith returns the ledger Status for account and credential with cloned maps and redacted messages.
func (r *Registry) statusWith(account Account, credential Credential) Status {
	var status Status
	if profile, key, ok := r.entry(account, credential); ok && r.pool != nil {
		status = r.pool.ledger(profile).Accounts[key]
	}
	status.Cooldowns = maps.Clone(status.Cooldowns)
	if status.Cooldowns == nil {
		status.Cooldowns = map[string]Cooldown{}
	}
	if status.Message != "" || status.Reason != "" || len(status.Cooldowns) > 0 {
		held := append(kept(account), credential.APIKey)
		status.Reason, status.Message = redact.Known(status.Reason, held...), redact.Known(status.Message, held...)
		for model, cooldown := range status.Cooldowns {
			if cooldown.Message != "" {
				cooldown.Message = redact.Known(cooldown.Message, held...)
				status.Cooldowns[model] = cooldown
			}
		}
	}
	return status
}

// save atomically updates account's ledger status under the file lock.
func (r *Registry) save(account Account, edit func(status *Status)) error {
	credential := Credential{}
	if account.Name == "" {
		found, ok := r.Credential(account)
		if !ok {
			return nil
		}
		credential = found
	}
	return r.saveWith(account, credential, edit)
}

// saveWith atomically updates the ledger status for account and credential.
func (r *Registry) saveWith(account Account, credential Credential, edit func(status *Status)) error {
	profile, key, ok := r.entry(account, credential)
	if !ok {
		return nil
	}
	return r.saveKey(profile, key, edit)
}

// saveKey updates one ledger entry, pruning expired cooldowns, stale strikes, and empty entries.
func (r *Registry) saveKey(profile, key string, edit func(status *Status)) error {
	if r.pool == nil {
		return nil
	}
	of, name, _ := strings.Cut(key, "/")
	return r.pool.changeLedger(profile, func(l *ledger) {
		if strings.HasPrefix(name, outsideMark) {
			for other := range l.Accounts {
				if was, held, _ := strings.Cut(other, "/"); was == of && held != name && strings.HasPrefix(held, outsideMark) {
					delete(l.Accounts, other)
				}
			}
		}
		status := l.Accounts[key]
		if status.Cooldowns == nil {
			status.Cooldowns = map[string]Cooldown{}
		}
		edit(&status)
		now := time.Now()
		for model, cooldown := range status.Cooldowns {
			if !now.Before(cooldown.Until) {
				delete(status.Cooldowns, model)
			}
		}
		if len(status.Cooldowns) == 0 {
			status.Cooldowns = nil
		}
		if status.Strikes > 0 && now.Sub(status.Struck) > streakReset {
			status.Strikes, status.Struck = 0, time.Time{}
		}
		if status.State == "" && status.Cooldowns == nil && status.Used.IsZero() && status.Strikes == 0 {
			delete(l.Accounts, key)
			return
		}
		l.Accounts[key] = status
	})
}

// Reset clears exhaustion, permanent refusal, all model cooldowns, and strike counts for account.
func (r *Registry) Reset(account Account) (bool, error) {
	status := r.Status(account)
	had := status.State != "" || len(status.Cooldowns) > 0
	if !had && status.Strikes == 0 {
		return false, nil
	}
	return had, r.save(account, func(status *Status) {
		status.clear()
		status.Cooldowns, status.Strikes, status.Struck = nil, 0, time.Time{}
	})
}

// Follow updates ledger keys when a provider or account is renamed or removed.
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
	return nil, errors.Join(err, c.pool.followPending(cfg.Profile(), change))
}
