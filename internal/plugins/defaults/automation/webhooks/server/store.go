package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What a webhook's name may be
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// How events of one thing are grouped so only the last of a burst runs
type Coalesce struct {
	// Payload field or template that names the thing, such as pull_request.number
	Key string `json:"key"`
	// Seconds of quiet after the last event before the group runs, and the longest the first event waits
	Window  float64 `json:"window_seconds,omitempty"`
	MaxWait float64 `json:"max_wait_seconds,omitempty"`
}

// One webhook: an address services post events to, and what each event does
type Hook struct {
	Name        string   `json:"-"`
	Description string   `json:"description,omitempty"`
	Events      []string `json:"events,omitempty"`
	// Secret events are signed with, which is never shown again once it was given
	Secret string `json:"secret,omitempty"`
	// Scheme of signature it takes, a name of pkg/hooksig, any of them when empty
	Scheme string `json:"scheme,omitempty"`
	// The secret before the last rotation, taken too until the overlap ends
	Previous      string    `json:"previous_secret,omitempty"`
	PreviousUntil time.Time `json:"previous_until,omitzero"`
	// It takes events with no signature, which only a listener of this computer alone may
	Unsigned bool     `json:"unsigned,omitempty"`
	Prompt   string   `json:"prompt,omitempty"`
	Skills   []string `json:"skills,omitempty"`
	// Writable lists the folders its runs change without asking, besides the session's folder.
	Writable    []string `json:"writable,omitempty"`
	Deliver     string   `json:"deliver,omitempty"`
	DeliverOnly bool     `json:"deliver_only,omitempty"`
	CronJob     string   `json:"cron_job,omitempty"`
	Script      string   `json:"script,omitempty"`
	// Filters each event must pass, a filter or a list of them all of which must pass
	Filters  json.RawMessage `json:"filters,omitempty"`
	Coalesce *Coalesce       `json:"coalesce,omitempty"`
	// Toolsets runs may use, nil for the usual ones and an empty list for none
	Toolsets *[]string `json:"toolsets,omitempty"`
	Disabled bool      `json:"disabled,omitempty"`
	Created  time.Time `json:"created_at"`
	// Feature that keeps the webhook and takes what comes to it, such as the event subscriptions of MCP servers; empty for a person's own
	Owner string `json:"owner,omitempty"`
	// How its events reach it, as the kind of that name takes them: the signed events services post when empty
	Kind string `json:"kind,omitempty"`
	// What a webhook of Microsoft Graph subscribes to: the resources, the kinds of change, and whether each notification carries the
	// changed resource
	Resources []string `json:"resources,omitempty"`
	Changes   []string `json:"changes,omitempty"`
	Data      bool     `json:"resource_data,omitempty"`
	// It is declared in the settings rather than made, at the key Setting names: never kept in the file of the webhooks. Why it can't be
	// changed here when an administrator declares it, and why it does not read, both in words, empty when it can and it does
	Declared bool   `json:"-"`
	Setting  string `json:"-"`
	Managed  string `json:"-"`
	Problem  string `json:"-"`
}

// Webhooks of one profile, kept in webhooks/hooks.json of its folder, each change made under a lock of the file
type Store struct {
	dir string
}

func storeOf(cfg *config.Config) *Store {
	return &Store{dir: folder(cfg)}
}

// Folder of the profile its webhooks are kept in
func folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "webhooks")
}

func (s *Store) path() string { return filepath.Join(s.dir, "hooks.json") }

// Webhooks by name, none when there is no file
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
		return nil, fmt.Errorf("The webhooks file %s can't be read: %v. Fix or move it to add webhooks again.", s.path(), err)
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

// Changes the webhooks under the lock of the file, saved when change returns no error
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
	// Only a changed list is written, and a file is made only once a profile has a webhook
	if bytes.Equal(before, data) || len(hooks) == 0 && !fsx.Exists(s.path()) {
		return nil
	}
	return fsx.Replace(s.path(), append(data, '\n'), 0o600)
}

// Webhooks in order of their names
func sorted(hooks map[string]*Hook) []*Hook {
	out := make([]*Hook, 0, len(hooks))
	for _, hook := range hooks {
		out = append(out, hook)
	}
	slices.SortFunc(out, func(a, b *Hook) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// A name as webhooks take it: lower case, spaces as hyphens
func normalName(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
}
