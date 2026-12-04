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

	"github.com/nickheyer/icebath/v2/internal/config"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
)

// Longest a change of what a profile keeps waits for another icebath's
const lockWait = 10 * time.Second

// How long a notification is remembered at most, past the four hours Graph posts one again for
const receiptsAge = 7 * 24 * time.Hour

// States of a subscription
const (
	// Graph has it and tells of the resource until it ends
	Active = "active"
	// It ended before it was renewed
	Expired = "expired"
	// Graph no longer lists it
	Missing = "missing"
	// Graph told that it removed it
	Removed = "removed"
)

// A subscription of Graph the keeper made, or took over, for a feature
type Subscription struct {
	ID string `json:"id"`
	// The feature and thing it is for, as the feature's want names it, and what a user calls it
	Owner string `json:"owner"`
	Title string `json:"title,omitempty"`
	// Resource and kinds of change it tells of, and whether its notifications carry the resource encrypted
	Resource string `json:"resource"`
	Change   string `json:"change"`
	Data     bool   `json:"data,omitempty"`
	// Where Graph posts its notifications and its news
	Address   string `json:"address"`
	Lifecycle string `json:"lifecycle,omitempty"`
	// What each of its notifications carries to show it is Graph's, never shown. Empty in what the host hands out
	Secret string `json:"secret,omitempty"`
	// Certificate the resource data of its notifications is encrypted for
	Certificate string    `json:"certificate,omitempty"`
	Expires     time.Time `json:"expires"`
	Made        time.Time `json:"made"`
	Renewed     time.Time `json:"renewed,omitzero"`
	// When it last brought a notification, and when Graph last told it missed some
	LastNotice time.Time `json:"last_notice,omitzero"`
	MissedAt   time.Time `json:"missed,omitzero"`
	Status     string    `json:"status"`
}

// Whether the subscription tells of its resource now
func (s Subscription) Live() bool {
	return s.Status == Active && s.Expires.After(time.Now())
}

// How long the news that Graph could not deliver some notifications of a subscription is told of
const missedShown = 7 * 24 * time.Hour

// Whether Graph told within the last week that it could not deliver some notifications of the subscription, so what changed then reached
// no feature
func (s Subscription) Missed() bool {
	return !s.MissedAt.IsZero() && time.Since(s.MissedAt) < missedShown
}

// What Graph refused of a feature's want the last time it was asked, kept until it is taken
type Refusal struct {
	Owner    string    `json:"owner"`
	Title    string    `json:"title,omitempty"`
	Resource string    `json:"resource"`
	Problem  string    `json:"problem"`
	At       time.Time `json:"at"`
}

// What a profile keeps of Microsoft Graph across restarts
type State struct {
	Subscriptions map[string]*Subscription `json:"subscriptions"`
	// By the owner of the want refused
	Refused map[string]Refusal `json:"refused,omitempty"`
	// Certificates resource data is encrypted for, the newest last. One is let go of once no subscription names it
	Certificates []graph.Certificate `json:"certificates,omitempty"`
	// When the keeper last looked at the subscriptions, and what that look could not do
	Kept     time.Time `json:"kept,omitzero"`
	Problems []string  `json:"problems,omitempty"`
}

// Folder of the profile's Microsoft Graph, and its files
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "msgraph")
}

func statePath(cfg *config.Config) string    { return filepath.Join(Folder(cfg), "subscriptions.json") }
func receiptsPath(cfg *config.Config) string { return filepath.Join(Folder(cfg), "receipts.json") }
func lockPath(cfg *config.Config) string     { return filepath.Join(Folder(cfg), ".lock") }

// File the icebath that keeps the subscriptions of a profile holds while it does
func keepLock(cfg *config.Config) string { return filepath.Join(Folder(cfg), "keep.lock") }

// What a profile keeps is changed one change at a time in this process, and under the folder's lock across processes
var stateMu sync.Mutex

// What the profile keeps, nothing before anything was kept
func load(cfg *config.Config) (*State, error) {
	state := &State{}
	data, err := os.ReadFile(statePath(cfg))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, state); err != nil {
			return nil, fmt.Errorf("The Microsoft Graph subscriptions in %s can't be read: %s. Move the file away, and they are created "+
				"again.", statePath(cfg), err.Error())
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

// Changes what the profile keeps and writes it whole. What change returns it failed for leaves it as it was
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

// The notifications of the profile taken lately, by their keys, with when each was taken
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
		// A file of receipts that does not read is started again: at worst a notification Graph posts again is taken twice
		return map[string]time.Time{}, nil
	}
	return out, nil
}

// Remembers the keys of notifications taken now, forgetting those past their age and the oldest past the number the settings keep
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

// The subscriptions the profile keeps, the soonest to end first: every one for no owner, those of a feature for an owner ending in a
// colon, otherwise those of the owner. Never with their secrets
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

// What Graph refused of the wants of the profile the last time they were asked for, and what the last look at the subscriptions could not
// do, those of an owner or a feature as Kept picks them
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

// When the keeper last looked at the subscriptions of the profile
func (g *Graph) Looked(cfg *config.Config) time.Time {
	state, err := load(cfg)
	if err != nil {
		return time.Time{}
	}
	return state.Kept
}
