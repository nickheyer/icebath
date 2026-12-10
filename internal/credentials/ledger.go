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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File in each profile's state folder that keeps what icebath learns of the profile's accounts as requests go out
const ledgerFile = "accounts.json"

// What the ledger key of the credential outside the accounts starts with, before a mark of its key, where an account's key has its name
const outsideMark = "~"

// What icebath learned of the accounts of one profile, by "<provider id>/<account name>"
type ledger struct {
	Accounts map[string]Status `json:"accounts,omitempty"`
}

// What icebath learned of one account
type Status struct {
	// Exhausted while it waits out a limit, Dead once its credential was refused for good, empty while nothing stands against it
	State string    `json:"state,omitempty"`
	At    time.Time `json:"at,omitzero"`
	Code  int       `json:"code,omitempty"`
	// Error code the refusal named, and its words with every secret masked
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// When the limit lifts, zero when the provider didn't say
	Resets time.Time `json:"resets,omitzero"`
	// Why the request was refused as the classifier read it, Unverified for a billing verdict read from a body a content filter also sends
	Verdict    provider.Reason `json:"verdict,omitempty"`
	Unverified bool            `json:"unverified,omitempty"`
	// Kind of the bench, which sizes it when the provider didn't say when it ends
	Kind string `json:"kind,omitempty"`
	// Transient benches of the key in a row, and when the last began
	Strikes int       `json:"strikes,omitempty"`
	Struck  time.Time `json:"struck,omitzero"`
	// Models the account may not use until the time each gives, its other models unaffected
	Cooldowns map[string]Cooldown `json:"cooldowns,omitempty"`
	// When a session last took the account
	Used time.Time `json:"used,omitzero"`
	// Fingerprint of the credential a refusal for good was seen on, so a new sign-in or key of the account is not held to it
	Seen string `json:"seen,omitempty"`
}

// Clears what stands against the account as a whole: its limit or the refusal for good of its credential. Its held back models, when a
// session last took it and the count of its transient benches stay
func (s *Status) clear() {
	s.State, s.At, s.Code, s.Reason, s.Message, s.Resets, s.Seen = "", time.Time{}, 0, "", "", time.Time{}, ""
	s.Verdict, s.Unverified, s.Kind = "", false, ""
}

// Key of an account in the ledger
func ledgerKey(provider, account string) string {
	return provider + "/" + account
}

// Where the ledger keeps the account: the profile and the key. The credential outside the accounts is kept by a mark of what it holds, so a
// new key starts with nothing against it. false for a credential outside the accounts that holds nothing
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
// number of the one it replaced. The cause of every bench is read with its secrets masked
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
	value = shown(value, profile)
	p.ledgers.mu.Lock()
	defer p.ledgers.mu.Unlock()
	if p.ledgers.kept == nil {
		p.ledgers.kept = map[string]keptLedger{}
	}
	p.ledgers.kept[path] = keptLedger{version: version, settled: settled, value: value}
	return value
}

// The ledger as it is read: the cause of every bench with the secrets the process knows of the profile and every credential shape masked,
// so a cause kept raw never reaches a reader
func shown(l ledger, profile string) ledger {
	known := redact.GotOf(profile)
	for key, status := range l.Accounts {
		if status.Message == "" && status.Reason == "" {
			continue
		}
		status.Reason, status.Message = Masked(status.Reason, known...), Masked(status.Message, known...)
		l.Accounts[key] = status
	}
	return l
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
	return fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		var l ledger
		if len(bytes.TrimSpace(old)) > 0 {
			if err := json.Unmarshal(old, &l); err != nil {
				// What the file holds can't be read as account states, so they start over: the ledger keeps only what requests learned, and a
				// file no write could change would keep every limit from being kept
				log.Warn().Str("path", path).Err(err).Msg("The account states could not be read, so they start over")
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
}

// Status of the account as the ledger of its profile holds it, the cause of its bench masked. For the credential outside the accounts, the
// status of the credential found there now
func (r *Registry) Status(account Account) Status {
	credential := Credential{}
	if account.Name == "" {
		credential, _ = r.Credential(account)
	}
	return r.statusWith(account, credential)
}

// Status of the account that holds the credential, which tells where the ledger keeps the credential outside the accounts. The maps are
// the reader's own, so no change to them reaches the ledger every reader shares
func (r *Registry) statusWith(account Account, credential Credential) Status {
	var status Status
	if profile, key, ok := r.entry(account, credential); ok && r.pool != nil {
		status = r.pool.ledger(profile).Accounts[key]
	}
	status.Cooldowns = maps.Clone(status.Cooldowns)
	if status.Cooldowns == nil {
		status.Cooldowns = map[string]Cooldown{}
	}
	if status.Message != "" || status.Reason != "" {
		held := append(kept(account), credential.APIKey)
		status.Reason, status.Message = redact.Known(status.Reason, held...), redact.Known(status.Message, held...)
	}
	return status
}

// Changes the status of the account under the lock of its ledger, the edit given the status as the file holds it at that moment. The
// credential outside the accounts is the one found there now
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

// Changes the status of the account that holds the credential as save does
func (r *Registry) saveWith(account Account, credential Credential, edit func(status *Status)) error {
	profile, key, ok := r.entry(account, credential)
	if !ok {
		return nil
	}
	return r.saveKey(profile, key, edit)
}

// Changes the status kept under the key of the profile's ledger: the passed cooldowns and a run of transient benches the key has been quiet
// since are dropped, and an account with nothing left to keep leaves the ledger. The credential outside the accounts is kept for its
// present key alone, so what a key it held before ran into goes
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

// Clears what stands against the account: its limit, its held back models, those a plan leaves out among them, and the count of its
// transient benches. Whether there was a limit or a held back model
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
