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

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/hookroutes"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File of the profile's webhooks folder the secrets of declared routes of kinds icebath carries are made from, never written into the routes
const declaredKeyFile = "declared.key"

// The routes the settings of the profile declare, read as they stand now so a change of the settings holds at once: each a webhook marked
// declared with the key it is declared at, why it can't be changed here when an administrator declares it, and why it does not read, which
// names its key. One that does not read is kept, so the screens and the doctor say why. A route of a kind whose events icebath carries gets
// its secret from the profile's key. A name a feature's route holds is refused, the feature's route kept
func (s *Service) declared(ctx context.Context, cfg *config.Config, made map[string]*Hook) []*Hook {
	table, _ := cfg.Get(webhooksconfig.Routes).(map[string]any)
	if len(table) == 0 {
		return nil
	}
	posted := func(kind string) bool { return s.of(&Hook{Kind: kind}).Posted }
	// A shared secret that names an unset variable gives no secret, so each route that takes it says why
	unshared := tools.Unusable(cfg, webhooksconfig.Secret)
	var out []*Hook
	for _, r := range hookroutes.Parse(webhooksconfig.Routes, table, cfg.GetString(webhooksconfig.Secret), posted) {
		folders, err := filesconfig.JobFolders(r.Writable)
		if err != nil {
			r.Problems = append(r.Problems, r.Key+".writable: "+err.Error())
		}
		if r.Shared && unshared != nil {
			r.Problems = append(r.Problems, r.Key+": "+unshared.Error())
		}
		hook := &Hook{Name: r.Name, Description: r.Description, Events: r.Events, Secret: r.Secret, Scheme: r.Scheme, Unsigned: r.Unsigned,
			Prompt: r.Prompt, Skills: r.Skills, Deliver: r.Deliver, DeliverOnly: r.DeliverOnly, CronJob: r.CronJob, Script: r.Script,
			Disabled: !r.Enabled, Kind: r.Kind, Resources: r.Resources, Changes: r.Changes, Data: r.ResourceData, Declared: true, Setting: r.Key,
			Writable: folders}
		if r.Filters != "" {
			hook.Filters = json.RawMessage(r.Filters)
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
				problems = append(problems, r.Key+": its secret could not be made: "+strs.Full(err.Error()))
			}
			hook.Secret = secret
		}
		if len(problems) == 0 {
			// Checked as a webhook made on the screen is, the job it names found by its name
			if err := (service{hooks: s}).check(ctx, cfg, hook); err != nil {
				problems = append(problems, r.Key+": "+strs.Full(err.Error()))
			}
		}
		hook.Problem = strings.Join(problems, " ")
		out = append(out, hook)
	}
	return out
}

// The webhooks of the profile: those made on the screen and by features, and the routes the settings declare over them, as alpha's static
// names win. A declared route is never written to the file of the webhooks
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

// The routes the settings of the profile declare, in the order of their names, and the names of webhooks made on the screen that a
// declared route of the same name hides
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

// The route of the name the settings declare, nil for none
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

// Why the webhook of the name can't be changed on the screen, as the settings declare it and no webhook of the name was made, empty when
// it can: a webhook made here that a declared route hides is still changed, renamed or removed here, which ends the clash
func (s *Service) unchangeable(ctx context.Context, cfg *config.Config, name string) string {
	if made, err := storeOf(cfg).Load(); err == nil && made[name] != nil {
		return ""
	}
	hook := s.declaredAs(ctx, cfg, name)
	switch {
	case hook == nil:
		return ""
	case hook.Managed != "":
		return "The webhook " + name + " is declared by your administrator, so it can't be changed or removed here. " + hook.Managed
	}
	return "The webhook " + name + " is declared in the settings at " + hook.Setting + ", so it changes there: open Settings, Webhooks, " +
		"Declared routes."
}

// Secret of a declared route of a kind whose events icebath carries: the HMAC of its name under the key of the profile's webhooks folder,
// made once under the lock of the webhooks, so every icebath of this computer signs and checks with the same
func declaredSecret(ctx context.Context, cfg *config.Config, name string) (string, error) {
	key, err := declaredKey(ctx, cfg)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("route:" + name))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// The key of the profile's declared routes, made with 32 random bytes the first time it is asked for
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

// The key a file holds as hex, an error for a file missing or holding no key of 32 bytes
func readKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) != 32 {
		return nil, errors.New("The declared routes key in " + path + " is damaged. Remove it, and a new key is created.")
	}
	return key, nil
}
