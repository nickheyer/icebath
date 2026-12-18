package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// namePattern restricts webhook names to lowercase alphanumeric characters, hyphens, and underscores.
var namePattern = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Coalesce configures burst grouping for related events.
type Coalesce struct {
	// Payload field path or template used as the grouping key (for example, pull_request.number).
	Key string `json:"key"`
	// Quiet period after the last event and maximum wait from the first event, in seconds.
	Window  float64 `json:"window_seconds,omitempty"`
	MaxWait float64 `json:"max_wait_seconds,omitempty"`
}

// Hook defines a configured, declared, or plugin-owned webhook.
type Hook struct {
	Name        string   `json:"-"`
	Description string   `json:"description,omitempty"`
	Events      []string `json:"events,omitempty"`
	// Signing secret; omitted when returned over RPC after creation.
	Secret string `json:"secret,omitempty"`
	// Signature scheme name from pkg/hooksig, or empty to accept any scheme.
	Scheme string `json:"scheme,omitempty"`
	// Previous secret accepted during the post-rotation overlap window.
	Previous      string    `json:"previous_secret,omitempty"`
	PreviousUntil time.Time `json:"previous_until,omitzero"`
	// Allow unsigned requests; only permitted on loopback-only listeners.
	Unsigned bool     `json:"unsigned,omitempty"`
	Prompt   string   `json:"prompt,omitempty"`
	Skills   []string `json:"skills,omitempty"`
	// Writable lists extra directories that webhook runs may modify without prompting.
	Writable    []string `json:"writable,omitempty"`
	Deliver     string   `json:"deliver,omitempty"`
	DeliverOnly bool     `json:"deliver_only,omitempty"`
	// Mirror also adds each delivered message to the receiving chat's conversation, so a reply there continues from it.
	Mirror  bool   `json:"mirror_to_session,omitempty"`
	CronJob string `json:"cron_job,omitempty"`
	Script  string `json:"script,omitempty"`
	// JSON filter object or array of filter objects that incoming events must satisfy.
	Filters  json.RawMessage `json:"filters,omitempty"`
	Coalesce *Coalesce       `json:"coalesce,omitempty"`
	// Allowed toolset names; nil uses defaults and an empty slice disables all toolsets.
	Toolsets *[]string `json:"toolsets,omitempty"`
	Disabled bool      `json:"disabled,omitempty"`
	Created  time.Time `json:"created_at"`
	// Plugin name for plugin-owned routes (for example, MCP subscriptions); empty for user-created hooks.
	Owner string `json:"owner,omitempty"`
	// Session of the agent that created the hook with its webhook tool; empty when a person or a plugin made it.
	Agent string `json:"agent_session,omitempty"`
	// Webhook kind name; defaults to signed HTTP POST events when empty.
	Kind string `json:"kind,omitempty"`
	// Microsoft Graph subscription settings: target resources, change types, and whether to include resource data.
	Resources []string `json:"resources,omitempty"`
	Changes   []string `json:"changes,omitempty"`
	Data      bool     `json:"resource_data,omitempty"`
	// Settings-declared route metadata (not persisted in hooks.json), including lock reason and validation errors.
	Declared bool   `json:"-"`
	Setting  string `json:"-"`
	Managed  string `json:"-"`
	Problem  string `json:"-"`
}

// Store persists a profile's webhooks in webhooks/hooks.json under a file lock.
type Store struct {
	dir string
}

func storeOf(cfg *config.Config) *Store {
	return &Store{dir: folder(cfg)}
}

// folder returns the webhooks directory for cfg.
func folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "webhooks")
}

func (s *Store) path() string { return filepath.Join(s.dir, "hooks.json") }

// File returns the path of the file holding the profile's webhooks and their signing secrets.
func File(cfg *config.Config) string { return storeOf(cfg).path() }

// Load reads all hooks from hooks.json, returning an empty map if the file does not exist.
func (s *Store) Load() (map[string]*Hook, error) {
	data, err := os.ReadFile(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]*Hook{}, nil
	}
	if err != nil {
		return nil, err
	}
	hooks := map[string]*Hook{}
	if err := json.Unmarshal(data, &hooks); err != nil {
		return nil, fmt.Errorf("The webhooks file %s cannot be read: %v. Fix or remove it to add webhooks.", s.path(), err)
	}
	for name, hook := range hooks {
		if hook == nil {
			delete(hooks, name)
			continue
		}
		hook.Name = name
	}
	return hooks, nil
}

// Change edits the webhooks under the file lock and saves them when change returns nil
func (s *Store) Change(ctx context.Context, change func(hooks map[string]*Hook) error) error {
	release, err := fsx.Lock(ctx, filepath.Join(s.dir, ".hooks.lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	hooks, err := s.Load()
	if err != nil {
		return err
	}
	before, err := json.MarshalIndent(hooks, "", "  ")
	if err != nil {
		return err
	}
	if err := change(hooks); err != nil {
		return err
	}
	data, err := json.MarshalIndent(hooks, "", "  ")
	if err != nil {
		return err
	}
	// Skip writing if unchanged, or if deleting from an absent file.
	if bytes.Equal(before, data) || len(hooks) == 0 && !fsx.Exists(s.path()) {
		return nil
	}
	return fsx.Replace(s.path(), append(data, '\n'), 0o600)
}

// sorted returns hooks sorted by name.
func sorted(hooks map[string]*Hook) []*Hook {
	out := make([]*Hook, 0, len(hooks))
	for _, hook := range hooks {
		out = append(out, hook)
	}
	slices.SortFunc(out, func(a, b *Hook) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// revisionOf returns a short digest of a stored webhook, which changes whenever any saved field of it does.
func revisionOf(hook *Hook) string {
	data, err := json.Marshal(hook)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte(hook.Name+"\x00"), data...))
	return hex.EncodeToString(sum[:8])
}

// normalName normalizes a webhook name to lowercase with hyphens.
func normalName(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
}
