package extensions

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	hub "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type packs struct {
	skills *skills.Registry
	hub    *hub.Hub
}

// The skills hub as the packs of extensions reach it: a skill a pack names found, fetched, set aside, scanned, placed and recorded by the
// hub's own pipeline, the skills it installed listed for an export and removed with the pack that brought them
func Register(registry *extensions.Registry, skillset *skills.Registry, h *hub.Hub) {
	registry.Register(packs{skills: skillset, hub: h})
}

// The hub brings no form of code and no kind of registration
func (packs) Runtimes() []extensions.Runtime { return nil }
func (packs) Kinds() []extensions.Kind       { return nil }

// Lines of what the hub said that went wrong or warn, kept as it says them
func heard(lines *[]string) hub.Say {
	return func(line hub.Line) {
		if line.Tone == hub.Bad || line.Tone == hub.Warn {
			if text := strings.TrimSpace(line.Text); text != "" {
				*lines = append(*lines, text)
			}
		}
	}
}

// Why the hub did not do what it was asked: the last thing that went wrong as it said it, otherwise the words given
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
		return extensions.Skill{}, failure(lines, "No source of the skills hub has "+id+".")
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
		return extensions.Skill{}, failure(lines, "The skills hub did not install "+id+".")
	}
	// The name it was placed under, as the hub's lock records it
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
