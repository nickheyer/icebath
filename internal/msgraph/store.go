package msgraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
)

// lockWait bounds cross-process state file lock acquisition.
const lockWait = 10 * time.Second

// receiptsAge is how long notification deduplication keys are retained.
const receiptsAge = 7 * 24 * time.Hour

// Subscription lifecycle states.
const (
	// Subscription is active on Microsoft Graph.
	Active = "active"
	// Subscription expired before renewal.
	Expired = "expired"
	// Subscription is missing from Microsoft Graph.
	Missing = "missing"
	// Microsoft Graph sent a subscriptionRemoved notice.
	Removed = "removed"
)

// Subscription represents a persisted Microsoft Graph subscription managed by icebath.
type Subscription struct {
	ID string `json:"id"`
	// Feature owner identifier and display title.
	Owner string `json:"owner"`
	Title string `json:"title,omitempty"`
	// Subscribed Graph resource, change types, and whether encrypted resource data is included.
	Resource string `json:"resource"`
	Change   string `json:"change"`
	Data     bool   `json:"data,omitempty"`
	// Notification and lifecycle webhook URLs.
	Address   string `json:"address"`
	Lifecycle string `json:"lifecycle,omitempty"`
	// Per-subscription verification secret (scrubbed before returning to callers).
	Secret string `json:"secret,omitempty"`
	// ID of the certificate used to encrypt resource data.
	Certificate string    `json:"certificate,omitempty"`
	Expires     time.Time `json:"expires"`
	Made        time.Time `json:"made"`
	Renewed     time.Time `json:"renewed,omitzero"`
	// Timestamps of the last received notification and missed-notification notice.
	LastNotice time.Time `json:"last_notice,omitzero"`
	MissedAt   time.Time `json:"missed,omitzero"`
	Status     string    `json:"status"`
}

// Live reports whether the subscription is active and unexpired.
func (s Subscription) Live() bool {
	return s.Status == Active && s.Expires.After(time.Now())
}

// missedShown is how long missed-notification warnings remain surfaced.
const missedShown = 7 * 24 * time.Hour

// Missed reports whether Graph reported missed notifications within the past week.
func (s Subscription) Missed() bool {
	return !s.MissedAt.IsZero() && time.Since(s.MissedAt) < missedShown
}

// Refusal records the last subscription creation or renewal error for an owner.
type Refusal struct {
	Owner    string    `json:"owner"`
	Title    string    `json:"title,omitempty"`
	Resource string    `json:"resource"`
	Problem  string    `json:"problem"`
	At       time.Time `json:"at"`
}

// State persists Microsoft Graph subscriptions, encryption certificates, and diagnostics per profile.
type State struct {
	Subscriptions map[string]*Subscription `json:"subscriptions"`
	// Refusal errors keyed by owner.
	Refused map[string]Refusal `json:"refused,omitempty"`
	// Encryption certificates ordered oldest to newest; pruned when unused.
	Certificates []graph.Certificate `json:"certificates,omitempty"`
	// Timestamp and errors from the most recent maintenance pass.
	Kept     time.Time `json:"kept,omitzero"`
	Problems []string  `json:"problems,omitempty"`
}

// Folder returns the profile's Microsoft Graph state directory.
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "msgraph")
}

func statePath(cfg *config.Config) string    { return filepath.Join(Folder(cfg), "subscriptions.json") }
func receiptsPath(cfg *config.Config) string { return filepath.Join(Folder(cfg), "receipts.json") }
func lockPath(cfg *config.Config) string     { return filepath.Join(Folder(cfg), ".lock") }

// keepLock returns the lock file path used to serialize subscription maintenance across processes.
func keepLock(cfg *config.Config) string { return filepath.Join(Folder(cfg), "keep.lock") }

// stateMu serializes in-process state updates alongside the cross-process file lock.
var stateMu sync.Mutex

// load reads the profile's Graph state, returning empty maps when the file does not exist.
func load(cfg *config.Config) (*State, error) {
	state := &State{}
	data, err := os.ReadFile(statePath(cfg))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, state); err != nil {
			return nil, fmt.Errorf("Failed to parse Microsoft Graph subscriptions in %s: %s. Remove or rename the file to recreate "+
				"them.", statePath(cfg), err.Error())
		}
	}
	if state.Subscriptions == nil {
		state.Subscriptions = map[string]*Subscription{}
	}
	if state.Refused == nil {
		state.Refused = map[string]Refusal{}
	}
	return state, nil
}

// update atomically loads, mutates, and persists Graph state under lock.
func update(ctx context.Context, cfg *config.Config, change func(state *State) error) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	release, err := fsx.Lock(ctx, lockPath(cfg), lockWait)
	if err != nil {
		return err
	}
	defer release()
	state, err := load(cfg)
	if err != nil {
		return err
	}
	if err := change(state); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(statePath(cfg), data, 0o600)
}

// receipts reads deduplicated notification keys and timestamps.
func receipts(cfg *config.Config) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	data, err := os.ReadFile(receiptsPath(cfg))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return out, nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		// Reset unreadable receipts files; worst case a retried notification is processed once more.
		return map[string]time.Time{}, nil
	}
	return out, nil
}

// remember records processed notification keys and prunes expired or excess entries.
func remember(ctx context.Context, cfg *config.Config, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	release, err := fsx.Lock(ctx, lockPath(cfg), lockWait)
	if err != nil {
		return err
	}
	defer release()
	kept, err := receipts(cfg)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, key := range keys {
		kept[key] = now
	}
	for key, at := range kept {
		if now.Sub(at) > receiptsAge {
			delete(kept, key)
		}
	}
	if most := max(cfg.GetInt(msgraphconfig.Receipts), 1); len(kept) > most {
		ordered := make([]string, 0, len(kept))
		for key := range kept {
			ordered = append(ordered, key)
		}
		slices.SortFunc(ordered, func(a, b string) int { return kept[a].Compare(kept[b]) })
		for _, key := range ordered[:len(ordered)-most] {
			delete(kept, key)
		}
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return fsx.Write(receiptsPath(cfg), data, 0o600)
}

// Kept returns stored subscriptions sorted by expiration, filtered by owner or "feature:" prefix, with secrets stripped.
func (g *Graph) Kept(cfg *config.Config, owner string) []Subscription {
	state, err := load(cfg)
	if err != nil {
		return nil
	}
	var out []Subscription
	for _, s := range state.Subscriptions {
		if owner != "" && s.Owner != owner && !(strings.HasSuffix(owner, ":") && strings.HasPrefix(s.Owner, owner)) {
			continue
		}
		kept := *s
		kept.Secret = ""
		out = append(out, kept)
	}
	slices.SortFunc(out, func(a, b Subscription) int { return a.Expires.Compare(b.Expires) })
	return out
}

// Refusals returns recorded subscription refusals (filtered by owner or prefix) and last-pass errors.
func (g *Graph) Refusals(cfg *config.Config, owner string) ([]Refusal, []string) {
	state, err := load(cfg)
	if err != nil {
		return nil, []string{err.Error()}
	}
	var out []Refusal
	for _, refusal := range state.Refused {
		if owner != "" && refusal.Owner != owner && !(strings.HasSuffix(owner, ":") && strings.HasPrefix(refusal.Owner, owner)) {
			continue
		}
		out = append(out, refusal)
	}
	slices.SortFunc(out, func(a, b Refusal) int { return strings.Compare(a.Owner, b.Owner) })
	return out, state.Problems
}

// Looked returns the timestamp of the last subscription maintenance pass.
func (g *Graph) Looked(cfg *config.Config) time.Time {
	state, err := load(cfg)
	if err != nil {
		return time.Time{}
	}
	return state.Kept
}
