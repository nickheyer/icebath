package extensions

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type packs struct {
	skills *skills.Registry
	hub    *hub.Hub
}

// Register adds the skills hub extension backend so packs can find, install, list, and remove skills.
func Register(registry *extensions.Registry, skillset *skills.Registry, h *hub.Hub) {
	registry.Register(packs{skills: skillset, hub: h})
}

// The skills hub provides no extension runtimes or custom kinds.
func (packs) Runtimes() []extensions.Runtime { return nil }
func (packs) Kinds() []extensions.Kind       { return nil }

// Collects warning and error lines emitted by hub operations.
func heard(lines *[]string) hub.Say {
	return func(line hub.Line) {
		if line.Tone == hub.Bad || line.Tone == hub.Warn {
			if text := strings.TrimSpace(line.Text); text != "" {
				*lines = append(*lines, text)
			}
		}
	}
}

// Returns the last recorded hub error message, or fallback if none was captured.
func failure(lines []string, otherwise string) error {
	if len(lines) > 0 {
		return errors.New(strs.Full(lines[len(lines)-1]))
	}
	return errors.New(otherwise)
}

func (p packs) Find(ctx context.Context, cfg *config.Config, id string) (extensions.Skill, error) {
	scope := p.skills.Scope(cfg, "")
	var lines []string
	meta, _, err := p.hub.Inspect(ctx, scope, id, heard(&lines))
	if err != nil {
		return extensions.Skill{}, err
	}
	if meta == nil {
		return extensions.Skill{}, failure(lines, "Skill "+id+" was not found in any skills hub source.")
	}
	skill := extensions.Skill{ID: cmp.Or(meta.Identifier, id), Name: meta.Name, Source: meta.Source, Trust: meta.Trust}
	installed := p.hub.InstalledIDs(scope)
	skill.Installed = installed[skill.ID] || installed[id]
	return skill, nil
}

func (p packs) Get(ctx context.Context, cfg *config.Config, id string) (extensions.Skill, error) {
	skill, err := p.Find(ctx, cfg, id)
	if err != nil || skill.Installed {
		return skill, err
	}
	scope := p.skills.Scope(cfg, "")
	var lines []string
	attempt, err := p.hub.Stage(ctx, scope, hub.Install{Identifier: skill.ID, Yes: true}, heard(&lines))
	switch {
	case err != nil:
		return extensions.Skill{}, err
	case attempt.Outcome == hub.Unchanged:
		skill.Installed = true
		return skill, nil
	case attempt.Outcome != hub.Installed:
		return extensions.Skill{}, failure(lines, "Failed to install skill "+id+" from the skills hub.")
	}
	// Look up the installed skill name recorded in the hub lockfile.
	for _, held := range p.Held(cfg) {
		if held.ID == skill.ID {
			return held, nil
		}
	}
	skill.Installed = true
	return skill, nil
}

func (p packs) Held(cfg *config.Config) []extensions.Skill {
	lock, err := skills.ReadLock(p.skills.Scope(cfg, "").Dir())
	if err != nil {
		return nil
	}
	var out []extensions.Skill
	for name, entry := range lock.Installed {
		if entry == nil {
			continue
		}
		out = append(out, extensions.Skill{ID: entry.Identifier, Name: name, Source: entry.Source, Trust: entry.Trust, Installed: true})
	}
	slices.SortFunc(out, func(a, b extensions.Skill) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (p packs) Drop(ctx context.Context, cfg *config.Config, name string) error {
	removed, why, err := p.hub.Uninstall(ctx, p.skills.Scope(cfg, ""), name)
	switch {
	case err != nil:
		return err
	case !removed:
		return errors.New(why)
	}
	return nil
}
