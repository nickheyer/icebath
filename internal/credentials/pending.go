package credentials

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// pendingFile stores rotated OAuth fields that failed to save into config so other processes do not reuse spent refresh tokens.
const pendingFile = "pending-rotations.json"

// globalPending is the scope of the pending-rotations store that global config sections share, kept beside the config every profile
// reads. No profile is named this way, so it never collides with a profile's own scope.
const globalPending = "\x00global"

// pendingEntry holds rotated fields waiting to be written back to config along with digests for the config values they replace.
type pendingEntry struct {
	Over   map[string]string `json:"over,omitempty"`
	Fields map[string]any    `json:"fields"`
}

// pendingStore maps ledger keys ("<provider id>/<account name>") to their uncommitted rotated fields.
type pendingStore struct {
	Accounts map[string]pendingEntry `json:"accounts,omitempty"`
}

// keptPending caches a parsed pending-rotations file alongside its settled file version.
type keptPending struct {
	version string
	settled bool
	value   pendingStore
}

// pendingCache caches parsed pending-rotations files keyed by file path.
type pendingCache struct {
	mu   sync.Mutex
	kept map[string]keptPending
}

// pendingScope returns the scope of the pending-rotations store for target: globalPending for an account kept in a global config
// section, which every profile reads the same values of, or the name of the profile that owns the account otherwise.
func pendingScope(target config.View) string {
	if cfg := target.Config(); cfg != nil && target.Prefix() != "" && cfg.Global(target.Prefix()) {
		return globalPending
	}
	return target.Profile()
}

// pendingPath returns the path to scope's pending-rotations store, or "" if unavailable.
func (p *pool) pendingPath(scope string) string {
	if p == nil || p.config == nil || scope == "" {
		return ""
	}
	if scope == globalPending {
		return filepath.Join(p.config.Dir(), "state", pendingFile)
	}
	return filepath.Join(p.config.ProfileDir(scope), "state", pendingFile)
}

// clonePending returns a deep copy of store so callers never share map state.
func clonePending(store pendingStore) pendingStore {
	if len(store.Accounts) == 0 {
		return pendingStore{}
	}
	copied := make(map[string]pendingEntry, len(store.Accounts))
	for k, entry := range store.Accounts {
		copied[k] = pendingEntry{Over: maps.Clone(entry.Over), Fields: cloneMap(entry.Fields)}
	}
	return pendingStore{Accounts: copied}
}

// decodePending decodes a pending-rotations JSON payload while preserving exact int64 numbers.
func decodePending(raw []byte) (pendingStore, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return pendingStore{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var store pendingStore
	if err := dec.Decode(&store); err != nil {
		return pendingStore{}, err
	}
	for k, entry := range store.Accounts {
		entry.Fields = normalizeMap(entry.Fields)
		store.Accounts[k] = entry
	}
	return store, nil
}

// normalizeMap converts json.Number values inside m into int64 (when exact) or float64 recursively.
func normalizeMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeValue(v)
	}
	return out
}

func normalizeValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		return normalizeMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeValue(item)
		}
		return out
	}
	return v
}

// cloneMap returns a deep copy of a JSON-compatible map.
func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch x := v.(type) {
		case map[string]any:
			out[k] = cloneMap(x)
		case []any:
			cp := make([]any, len(x))
			copy(cp, x)
			out[k] = cp
		default:
			out[k] = v
		}
	}
	return out
}

// readPending loads scope's pending-rotations store, using the cached copy while the file version is settled and unchanged.
func (p *pool) readPending(scope string) pendingStore {
	path := p.pendingPath(scope)
	if path == "" {
		return pendingStore{}
	}
	version, settled := fsx.Settled(path)
	p.pending.mu.Lock()
	kept, ok := p.pending.kept[path]
	p.pending.mu.Unlock()
	if ok && kept.settled && kept.version == version {
		return clonePending(kept.value)
	}
	raw, err := os.ReadFile(path)
	var value pendingStore
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		log.Warn().Str("path", path).Err(err).Msg("Failed to read pending rotations")
	default:
		if parsed, decErr := decodePending(raw); decErr != nil {
			log.Warn().Str("path", path).Err(decErr).Msg("Failed to parse pending rotations")
		} else {
			value = parsed
		}
	}
	if settled {
		p.pending.mu.Lock()
		if p.pending.kept == nil {
			p.pending.kept = map[string]keptPending{}
		}
		p.pending.kept[path] = keptPending{version: version, settled: true, value: clonePending(value)}
		p.pending.mu.Unlock()
	}
	return clonePending(value)
}

// changePending atomically updates scope's pending-rotations file with mode 0600 under an advisory file lock.
func (p *pool) changePending(scope string, edit func(s *pendingStore)) error {
	if p == nil || p.config == nil || scope == "" {
		return nil
	}
	path := p.pendingPath(scope)
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		store, decErr := decodePending(old)
		if decErr != nil {
			log.Warn().Str("path", path).Err(decErr).Msg("Unreadable pending rotations store; resetting")
			store = pendingStore{}
		}
		if store.Accounts == nil {
			store.Accounts = map[string]pendingEntry{}
		}
		edit(&store)
		data, err := json.MarshalIndent(store, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	})
	p.pending.mu.Lock()
	delete(p.pending.kept, path)
	p.pending.mu.Unlock()
	return err
}

// savePending records uncommitted rotated fields for key in scope's pending store. While target still holds what an entry already
// there replaces, the two are one rotation config has yet to take: the earlier digests stay, and each rotated field keeps its newest
// value, so a later refresh that rotates fewer fields does not lose the ones only an earlier refresh rotated.
func (p *pool) savePending(scope, key string, target config.View, entry pendingEntry) error {
	if p == nil || scope == "" || key == "" || len(entry.Fields) == 0 {
		return nil
	}
	copied := pendingEntry{Over: maps.Clone(entry.Over), Fields: cloneMap(entry.Fields)}
	return p.changePending(scope, func(s *pendingStore) {
		if existing, ok := s.Accounts[key]; ok && len(existing.Fields) > 0 && matchesSnapshot(target, existing.Over) {
			mergedOver := maps.Clone(existing.Over)
			if mergedOver == nil {
				mergedOver = map[string]string{}
			}
			for field, digest := range copied.Over {
				if _, tracked := mergedOver[field]; !tracked {
					mergedOver[field] = digest
				}
			}
			mergedFields := cloneMap(existing.Fields)
			for field, value := range copied.Fields {
				mergedFields[field] = value
			}
			s.Accounts[key] = pendingEntry{Over: mergedOver, Fields: mergedFields}
			return
		}
		s.Accounts[key] = copied
	})
}

// clearPending removes any stored pending rotation entry for key from scope's store without creating the file if absent.
func (p *pool) clearPending(scope, key string) error {
	if p == nil || scope == "" || key == "" {
		return nil
	}
	if _, ok := p.readPending(scope).Accounts[key]; !ok {
		return nil
	}
	return p.changePending(scope, func(s *pendingStore) {
		delete(s.Accounts, key)
	})
}

// followPending updates or removes pending rotation keys when a provider or account is renamed or deleted, in profile's store and in
// the store global sections share.
func (p *pool) followPending(profile string, change provider.Change) error {
	if p == nil {
		return nil
	}
	var errs []error
	for _, scope := range []string{profile, globalPending} {
		if scope == "" {
			continue
		}
		current := p.readPending(scope)
		if len(current.Accounts) == 0 {
			continue
		}
		err := p.changePending(scope, func(s *pendingStore) {
			for _, k := range slices.Sorted(maps.Keys(s.Accounts)) {
				providerID, account, _ := strings.Cut(k, "/")
				if providerID != change.Provider || change.Account != "" && account != change.Account {
					continue
				}
				entry := s.Accounts[k]
				delete(s.Accounts, k)
				switch {
				case change.To == "":
				case change.Account == "":
					s.Accounts[ledgerKey(change.To, account)] = entry
				default:
					s.Accounts[ledgerKey(providerID, change.To)] = entry
				}
			}
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// fieldDigest hashes a field value so pending entries can detect when config was replaced externally.
func fieldDigest(value any) string {
	var text string
	switch v := value.(type) {
	case nil:
		text = ""
	case string:
		text = v
	case int:
		text = strconv.FormatInt(int64(v), 10)
	case int64:
		text = strconv.FormatInt(v, 10)
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		text = fmt.Sprint(v)
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

// snapshotFields hashes the current on-disk values of every key in fields before a Rewrite attempt.
func snapshotFields(view config.View, fields map[string]any) map[string]string {
	if len(fields) == 0 {
		return nil
	}
	over := make(map[string]string, len(fields))
	for name := range fields {
		over[name] = fieldDigest(view.Get(name))
	}
	return over
}

// matchesSnapshot reports whether view's current on-disk values still match the digests captured when Rewrite failed.
func matchesSnapshot(view config.View, over map[string]string) bool {
	for name, digest := range over {
		if fieldDigest(view.Get(name)) != digest {
			return false
		}
	}
	return true
}

// pendingFields returns uncommitted rotated fields that still apply to account, or nil if none exist.
func (r *Registry) pendingFields(account Account) map[string]any {
	p := r.root().pool
	if p == nil || account.Name == "" || account.Provider.ID == "" {
		return nil
	}
	target := account.targetFields()
	scope := pendingScope(target)
	if scope == "" {
		return nil
	}
	entry, ok := p.readPending(scope).Accounts[ledgerKey(account.Provider.ID, account.Name)]
	if !ok || len(entry.Fields) == 0 || !matchesSnapshot(target, entry.Over) {
		return nil
	}
	return cloneMap(entry.Fields)
}

// withPending overlays any uncommitted rotated fields onto account.Fields while preserving the underlying view for writes.
func (r *Registry) withPending(account Account) Account {
	pending := r.pendingFields(account)
	if len(pending) == 0 {
		return account
	}
	base := account.targetFields()
	account.base = &base
	account.Fields = overlayView(base, pending)
	return account
}

// flushPending writes any uncommitted rotated fields back to config and removes them from the pending store on success.
func (r *Registry) flushPending(account Account) {
	p := r.root().pool
	if p == nil || account.Name == "" || account.Provider.ID == "" {
		return
	}
	target := account.targetFields()
	scope := pendingScope(target)
	if scope == "" {
		return
	}
	key := ledgerKey(account.Provider.ID, account.Name)
	entry, ok := p.readPending(scope).Accounts[key]
	if !ok || len(entry.Fields) == 0 {
		return
	}
	// Drop stale entries when the user has already replaced the account's credentials in config.
	if !matchesSnapshot(target, entry.Over) {
		if err := p.clearPending(scope, key); err != nil {
			log.Warn().Str("account", target.Prefix()).Err(err).Msg("Failed to prune stale pending rotated tokens")
		}
		return
	}
	if err := account.rewriteFields(entry.Fields); err != nil {
		// An account that is gone from config takes its pending rotation with it, so nothing tries to flush it again.
		if !errors.Is(err, config.ErrGone) {
			log.Warn().Str("account", target.Prefix()).Err(err).Msg("Failed to flush pending rotated tokens to config")
			return
		}
	}
	if err := p.clearPending(scope, key); err != nil {
		log.Warn().Str("account", target.Prefix()).Err(err).Msg("Failed to clear flushed pending rotated tokens")
	}
}

// overlayView returns a config.View that reads pending values before falling back to base.
func overlayView(base config.View, pending map[string]any) config.View {
	cfg := base.Config()
	prefix := base.Prefix()
	if cfg == nil || prefix == "" || len(pending) == 0 {
		return base
	}
	values := make(map[string]any, len(pending)+1)
	for name, value := range pending {
		values[base.Key(name)] = value
	}
	// Overlay into the enclosing root table (such as "providers") so table-backed Config.Get reads see pending fields.
	parts := strings.Split(prefix, ".")
	if len(parts) > 1 {
		root := parts[0]
		if table, ok := cfg.Stored(root).(map[string]any); ok {
			cloned := cloneMap(table)
			cur := cloned
			for _, part := range parts[1:] {
				next, ok := cur[part].(map[string]any)
				if !ok {
					next = map[string]any{}
				} else {
					next = cloneMap(next)
				}
				cur[part] = next
				cur = next
			}
			for name, value := range pending {
				if value == nil {
					delete(cur, name)
				} else {
					cur[name] = value
				}
			}
			values[root] = cloned
		}
	}
	return cfg.With(&config.Layer{Values: values}).View(prefix)
}
