package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/hookroutes"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// declaredKeyFile stores the profile key used to derive HMAC secrets for internal declared routes.
const declaredKeyFile = "declared.key"

// declared loads routes configured in settings, preserving invalid routes so status and doctor checks can report them.
func (s *Service) declared(ctx context.Context, cfg *config.Config, made map[string]*Hook) []*Hook {
	table, _ := cfg.Get(webhooksconfig.Routes).(map[string]any)
	if len(table) == 0 {
		return nil
	}
	posted := func(kind string) bool { return s.of(&Hook{Kind: kind}).Posted }
	// Flag routes that reference a shared secret pointing to an unset environment variable.
	unshared := tools.Unusable(cfg, webhooksconfig.Secret)
	var out []*Hook
	for _, r := range hookroutes.Parse(webhooksconfig.Routes, table, cfg.GetString(webhooksconfig.Secret), posted) {
		folders, err := toolsconfig.JobFolders(r.Writable)
		if err != nil {
			r.Problems = append(r.Problems, r.Key+".writable: "+err.Error())
		}
		if r.Shared && unshared != nil {
			r.Problems = append(r.Problems, r.Key+": "+unshared.Error())
		}
		hook := &Hook{Name: r.Name, Description: r.Description, Events: r.Events, Secret: r.Secret, Scheme: r.Scheme, Unsigned: r.Unsigned,
			Prompt: r.Prompt, Skills: r.Skills, Deliver: r.Deliver, DeliverOnly: r.DeliverOnly, CronJob: r.CronJob, Script: r.Script,
			Disabled: !r.Enabled, Kind: r.Kind, Resources: r.Resources, Changes: r.Changes, Data: r.ResourceData, Declared: true, Setting: r.Key,
			Writable: folders, Mirror: r.Mirror}
		if r.Filters != "" {
			hook.Filters = json.RawMessage(r.Filters)
		}
		// A declared route reads an empty destination the way Save does: a route that runs the agent delivers to icebath's notices.
		if hook.Deliver == "" && !hook.DeliverOnly && hook.CronJob == "" {
			hook.Deliver = noticeTarget
		}
		if r.CoalesceKey != "" {
			hook.Coalesce = &Coalesce{Key: r.CoalesceKey, Window: r.CoalesceWindow, MaxWait: r.CoalesceMaxWait}
		}
		if r.Restricted {
			toolsets := slices.Clip(r.Toolsets)
			if toolsets == nil {
				toolsets = []string{}
			}
			hook.Toolsets = &toolsets
		}
		if lock := cfg.Lock(r.Key); lock != nil {
			hook.Managed = lock.Refusal()
		}
		problems := r.Problems
		if old := made[hook.Name]; old != nil && old.Owner != "" {
			problems = append(problems, r.Key+": the name is already used by a route from "+old.Owner+". Give the declared route another name.")
		}
		if !s.of(hook).Posted && len(problems) == 0 {
			secret, err := declaredSecret(ctx, cfg, hook.Name)
			if err != nil {
				problems = append(problems, r.Key+": failed to derive secret: "+strs.Full(err.Error()))
			}
			hook.Secret = secret
		}
		if len(problems) == 0 {
			// Validate using the same rules as saved webhooks, resolving cron jobs by name.
			if err := (service{hooks: s}).check(ctx, cfg, hook); err != nil {
				problems = append(problems, r.Key+": "+strs.Full(err.Error()))
			}
		}
		hook.Problem = strings.Join(problems, " ")
		out = append(out, hook)
	}
	return out
}

// routes returns all webhooks for the profile, overlaying declared settings routes on user-created hooks while preserving plugin-owned routes.
func (s *Service) routes(ctx context.Context, cfg *config.Config) (map[string]*Hook, error) {
	hooks, err := storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	for _, hook := range s.declared(ctx, cfg, hooks) {
		if old := hooks[hook.Name]; old != nil && old.Owner != "" {
			continue
		}
		hooks[hook.Name] = hook
	}
	return hooks, nil
}

// Declared returns all routes declared in settings and the names of any user-created webhooks they shadow.
func (s *Service) Declared(ctx context.Context, cfg *config.Config) ([]*Hook, []string, error) {
	made, err := storeOf(cfg).Load()
	if err != nil {
		return nil, nil, err
	}
	declared := s.declared(ctx, cfg, made)
	var hidden []string
	for _, hook := range declared {
		if old := made[hook.Name]; old != nil && old.Owner == "" {
			hidden = append(hidden, hook.Name)
		}
	}
	return declared, hidden, nil
}

// declaredAs returns the declared route matching name, or nil if none exists.
func (s *Service) declaredAs(ctx context.Context, cfg *config.Config, name string) *Hook {
	declared, _, err := s.Declared(ctx, cfg)
	if err != nil {
		return nil
	}
	for _, hook := range declared {
		if hook.Name == name {
			return hook
		}
	}
	return nil
}

// unchangeable explains why a declared route cannot be changed with Save, Rotate or Remove, or returns "" if an editable saved hook
// exists or no declared route matches.
func (s *Service) unchangeable(ctx context.Context, cfg *config.Config, name string) string {
	if made, err := storeOf(cfg).Load(); err == nil && made[name] != nil {
		return ""
	}
	hook := s.declaredAs(ctx, cfg, name)
	switch {
	case hook == nil:
		return ""
	case hook.Managed != "":
		return "The webhook " + name + " is declared by your administrator, so it cannot be changed or removed. " + hook.Managed
	}
	return "The webhook " + name + " is configured in settings at " + hook.Setting + ". Change it under Webhooks, Declared routes in /settings."
}

// declaredSecret derives the deterministic HMAC secret for an internal declared route from the profile key.
func declaredSecret(ctx context.Context, cfg *config.Config, name string) (string, error) {
	key, err := declaredKey(ctx, cfg)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("route:" + name))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// declaredKey reads or creates the 32-byte profile key for declared routes.
func declaredKey(ctx context.Context, cfg *config.Config) ([]byte, error) {
	path := filepath.Join(folder(cfg), declaredKeyFile)
	if key, err := readKey(path); err == nil {
		return key, nil
	}
	release, err := fsx.Lock(ctx, filepath.Join(folder(cfg), ".hooks.lock"), lockWait)
	if err != nil {
		return nil, err
	}
	defer release()
	if key, err := readKey(path); err == nil {
		return key, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := fsx.Write(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// readKey decodes a 32-byte hex key from path.
func readKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) != 32 {
		return nil, errors.New("The declared routes key in " + path + " is invalid. Remove it to generate a new key.")
	}
	return key, nil
}
