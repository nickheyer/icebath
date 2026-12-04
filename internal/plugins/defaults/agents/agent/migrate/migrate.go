package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	providers *provider.Registry
}

// What of another agent's setup the agent itself takes: the model it answers with and how hard it thinks, who it is in the profile's
// SOUL.md, and the instruction files it reads in the folders it works in
func Register(registry *migrate.Registry, providers *provider.Registry) {
	l := landers{providers: providers}
	registry.Register(migrate.Landers{
		{Kind: migrate.Model{}.Kind(), Plan: l.planModel, Land: l.landModel, Undo: l.undoModel},
		{Kind: migrate.Identity{}.Kind(), Plan: l.planIdentity, Land: l.landIdentity, Undo: l.undoFile},
		{Kind: migrate.Instructions{}.Kind(), Plan: l.planInstructions, Land: l.landInstructions, Undo: l.undoFile},
	})
}

// Finds the provider of the profile the model names: one of that name, otherwise the first of that kind, otherwise the first whose title
// says it; the kind it is of when the profile has none of it yet. Why when icebath knows neither
func (l landers) provider(cfg *config.Config, name string) (string, provider.Spec, string) {
	instances := l.providers.Instances(cfg)
	if name == "" {
		if current := cfg.GetString(agentconfig.Provider); current != "" {
			return current, provider.Spec{}, ""
		}
		if len(instances) > 0 {
			return instances[0].ID, provider.Spec{}, ""
		}
		return "", provider.Spec{}, "It has no provider, and the profile has no provider yet."
	}
	slug := migrate.Slug(name, "")
	for _, match := range []func(provider.Instance) bool{
		func(i provider.Instance) bool { return i.ID == strings.ToLower(name) || i.ID == slug },
		func(i provider.Instance) bool {
			spec, ok := l.providers.Spec(name)
			return ok && i.Spec.Name == spec.Name
		},
		func(i provider.Instance) bool { return strings.EqualFold(i.Label(), name) },
	} {
		if at := slices.IndexFunc(instances, match); at >= 0 {
			return instances[at].ID, provider.Spec{}, ""
		}
	}
	if spec, ok := l.providers.Spec(name); ok {
		return "", spec, ""
	}
	return "", provider.Spec{}, "The profile has no provider " + name + ", and icebath has no provider kind with that name."
}

// The model a short name stands for among the models the kind of the provider lists, newest first, such as opus for the newest Claude
// Opus. The name itself for a full one or one no listed model shares
func (l landers) resolved(cfg *config.Config, id string, spec provider.Spec, name string) string {
	if id != "" {
		if instance, ok := l.providers.Instance(cfg, id); ok {
			spec = instance.Spec
		}
	}
	short := strings.ToLower(strings.TrimSpace(name))
	if short == "" || slices.Contains(spec.StaticModels, name) || strings.ContainsAny(short, "0123456789/.:") {
		return name
	}
	for _, model := range spec.StaticModels {
		if lower := strings.ToLower(model); strings.Contains(lower, "-"+short+"-") || strings.HasSuffix(lower, "-"+short) {
			return model
		}
	}
	return name
}

// Settings a model of another agent sets, with the values it gives them, the provider being the one of the profile it resolved to
func sets(v migrate.Model, provider string) [][2]any {
	var out [][2]any
	if strings.TrimSpace(v.Name) != "" {
		out = append(out, [2]any{agentconfig.Provider, provider}, [2]any{agentconfig.Model, v.Name})
	}
	if v.Effort != "" {
		out = append(out, [2]any{agentconfig.ReasoningEffort, v.Effort})
	}
	if v.Turns > 0 {
		out = append(out, [2]any{agentconfig.MaxTurns, v.Turns})
	}
	if v.Seconds > 0 {
		out = append(out, [2]any{agentconfig.RunBudget, v.Seconds})
	}
	return out
}

// Digest of what the settings of the keys hold now, which tells a later import or an undo whether they changed since
func holding(cfg *config.Config, keys []string) string {
	values := map[string]any{}
	for _, key := range keys {
		values[key] = cfg.Get(key)
	}
	return migrate.Digest(values)
}

// The key each change sets, in their order
func keysOf(changes [][2]any) []string {
	var out []string
	for _, change := range changes {
		out = append(out, change[0].(string))
	}
	return out
}

// Model as a user reads it, its provider first
func named(provider, model string) string {
	if provider == "" {
		return model
	}
	return provider + " / " + model
}

// What a model thing sets besides the model, in words
func besides(v migrate.Model) []string {
	var out []string
	if v.Effort != "" {
		out = append(out, "thinking "+v.Effort)
	}
	if v.Turns > 0 {
		out = append(out, fmt.Sprintf("at most %d steps a reply", v.Turns))
	}
	if v.Seconds > 0 {
		out = append(out, fmt.Sprintf("at most %d seconds a reply", v.Seconds))
	}
	return out
}

func (l landers) planModel(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Model)
	more := besides(v)
	if strings.TrimSpace(v.Name) == "" {
		if len(more) == 0 {
			return migrate.Fit{State: migrate.Refused, Why: "It has no model and no agent settings."}
		}
		changes := sets(v, "")
		fit := migrate.Fit{To: "Model", Digest: holding(cfg, keysOf(changes)), Does: "The agent answers " + strs.And(more)}
		same, written := true, false
		for _, change := range changes {
			same = same && fmt.Sprint(cfg.Get(change[0].(string))) == fmt.Sprint(change[1])
			written = written || cfg.Holds(change[0].(string))
		}
		switch {
		case same:
			fit.State, fit.Does = migrate.Same, "The agent answers "+strs.And(more)+" already"
		case written:
			fit.State, fit.Held, fit.Settles = migrate.Differs, "the profile sets how the agent answers already", []migrate.Settle{migrate.Replace}
		default:
			fit.State = migrate.Fresh
		}
		return fit
	}
	id, spec, why := l.provider(cfg, v.Provider)
	if why != "" {
		return migrate.Fit{State: migrate.Refused, Why: why}
	}
	v.Name = l.resolved(cfg, id, spec, v.Name)
	held := named(cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
	fit := migrate.Fit{To: "Model", Digest: holding(cfg, keysOf(sets(v, id)))}
	target := named(id, v.Name)
	if id == "" {
		target = named(strs.Filled(spec.DisplayName, spec.Name), v.Name)
		fit.Note = "It needs a provider of " + strs.Filled(spec.DisplayName, spec.Name) + ", which comes with this setup or is added on the " +
			"Providers page."
	}
	switch {
	case id != "" && held == target && (v.Effort == "" || cfg.GetString(agentconfig.ReasoningEffort) == v.Effort):
		fit.State, fit.Does = migrate.Same, "The agent answers with "+target+" already"
	case cfg.Holds(agentconfig.Model):
		fit.State, fit.Held, fit.Settles = migrate.Differs, "the agent answers with "+held, []migrate.Settle{migrate.Replace}
		fit.Does = "The agent answers with " + target
	default:
		fit.State, fit.Does = migrate.Fresh, "The agent answers with "+target
	}
	if len(more) > 0 {
		fit.Does += ", " + strs.And(more)
	}
	return fit
}

func (l landers) landModel(_ context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Model)
	id := ""
	if strings.TrimSpace(v.Name) != "" {
		found, spec, why := l.provider(cfg, v.Provider)
		switch {
		case why != "":
			return migrate.Landed{}, errors.New(why)
		case found == "":
			return migrate.Landed{}, fmt.Errorf("The profile has no provider of %s for it. Add one on the Providers page, then bring it in again.",
				strs.Filled(spec.DisplayName, spec.Name))
		}
		id = found
		v.Name = l.resolved(cfg, id, spec, v.Name)
	}
	changes := sets(v, id)
	keys := keysOf(changes)
	before := map[string]any{}
	for _, key := range keys {
		if cfg.Holds(key) {
			before[key] = cfg.Written(key)
		} else {
			before[key] = nil
		}
	}
	for _, change := range changes {
		if err := cfg.Change(change[0].(string), change[1]); err != nil {
			return migrate.Landed{}, err
		}
	}
	said := "The agent answers"
	if id != "" {
		said += " with " + named(cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model))
		if more := besides(v); len(more) > 0 {
			said += ", " + strs.And(more)
		}
	} else {
		said += " " + strs.And(besides(v))
	}
	return migrate.Landed{Did: migrate.Replaced, Name: agentconfig.Model, Before: before, Parts: keys, Digest: holding(cfg, keys),
		Said: said + "."}, nil
}

// Puts the settings of the model back as they were before the import, unless they changed since
func (l landers) undoModel(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if holding(cfg, landed.Parts) != landed.Digest {
		return "The agent settings changed after the import, so they were left alone.", nil
	}
	before, _ := landed.Before.(map[string]any)
	for _, key := range landed.Parts {
		if err := cfg.Change(key, before[key]); err != nil {
			return "", err
		}
	}
	return "The agent answers with " + named(cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model)) + " again, as before the import.", nil
}

// Path of the profile's SOUL.md
func soul(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "SOUL.md")
}

// Text of a file, and whether it is there
func read(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// Text an identity is written as: its name as the heading, then its text
func identityText(v migrate.Identity) string {
	text := strings.TrimSpace(v.Text)
	if v.Name != "" && !strings.HasPrefix(text, "#") {
		text = "# " + v.Name + "\n\n" + text
	}
	return text + "\n"
}

func (l landers) planIdentity(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Identity)
	if strings.TrimSpace(v.Text) == "" {
		return migrate.Fit{State: migrate.Refused, Why: "It says nothing."}
	}
	path := soul(cfg)
	held, there := read(path)
	fit := migrate.Fit{To: fsx.Tilde(path), Digest: migrate.Digest(held)}
	switch {
	case there && strings.Contains(held, strings.TrimSpace(v.Text)):
		fit.State, fit.Does = migrate.Same, "SOUL.md says it already"
	case !there || strings.TrimSpace(held) == "" || strings.TrimSpace(held) == strings.TrimSpace(provider.Identity):
		fit.State, fit.Does = migrate.Fresh, "Writes who the agent is into SOUL.md, in place of the identity it starts with"
	default:
		fit.State, fit.Held = migrate.Differs, "SOUL.md says who the agent is otherwise"
		fit.Does, fit.Settles = "Writes who the agent is into SOUL.md", []migrate.Settle{migrate.Replace, migrate.Merge}
	}
	return fit
}

func (l landers) landIdentity(_ context.Context, cfg *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Identity)
	return write(soul(cfg), identityText(v), settle, 0o600, "SOUL.md")
}

// Path of an instruction file in its folder
func instructions(v migrate.Instructions) string {
	return filepath.Join(fsx.ExpandHome(v.Folder), filepath.Base(v.Name))
}

func (l landers) planInstructions(_ context.Context, _ *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Instructions)
	if strings.TrimSpace(v.Folder) == "" {
		return migrate.Fit{State: migrate.Refused, Why: "It needs a target folder. Give one to import it."}
	}
	if !fsx.IsDir(fsx.ExpandHome(v.Folder)) {
		return migrate.Fit{State: migrate.Refused, Why: "There is no folder " + v.Folder + "."}
	}
	path := instructions(v)
	held, there := read(path)
	fit := migrate.Fit{To: fsx.Tilde(path), Digest: migrate.Digest(held)}
	switch {
	case there && strings.TrimSpace(held) == strings.TrimSpace(v.Text):
		fit.State, fit.Does = migrate.Same, v.Name+" says it already"
	case !there:
		fit.State, fit.Does = migrate.Fresh, "Writes "+v.Name+" there, which the agent reads when it works in that folder"
	default:
		fit.State, fit.Held = migrate.Differs, v.Name+" there says otherwise"
		fit.Does, fit.Settles = "Writes "+v.Name+" there", []migrate.Settle{migrate.Replace, migrate.Merge}
	}
	return fit
}

func (l landers) landInstructions(_ context.Context, _ *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Instructions)
	return write(instructions(v), strings.TrimSpace(v.Text)+"\n", settle, 0o644, v.Name)
}

// Writes a file of text in place of what it held, or after it to merge, keeping what it held for an undo
func write(path, text string, settle migrate.Settle, perm os.FileMode, name string) (migrate.Landed, error) {
	held, there := read(path)
	landed := migrate.Landed{Did: migrate.Added, Name: path}
	if there {
		landed.Did, landed.Before = migrate.Replaced, held
		if settle == migrate.Merge {
			landed.Did = migrate.Merged
			text = strings.TrimRight(held, "\n") + "\n\n" + text
		}
	}
	if err := fsx.Replace(path, []byte(text), perm); err != nil {
		return migrate.Landed{}, err
	}
	landed.Digest = migrate.Digest(text)
	landed.Said = "Wrote " + name + " at " + fsx.Tilde(path) + "."
	return landed, nil
}

// Puts a file back as it was before the import, or removes one it made, unless it changed since
func (l landers) undoFile(_ context.Context, _ *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	held, there := read(landed.Name)
	if !there {
		return fsx.Tilde(landed.Name) + " was gone already.", nil
	}
	if migrate.Digest(held) != landed.Digest {
		return fsx.Tilde(landed.Name) + " changed after the import, so it was left alone.", nil
	}
	if before, ok := landed.Before.(string); ok && landed.Did != migrate.Added {
		if err := fsx.Replace(landed.Name, []byte(before), 0o600); err != nil {
			return "", err
		}
		return "Restored " + fsx.Tilde(landed.Name) + ".", nil
	}
	if err := os.Remove(landed.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return "Removed " + fsx.Tilde(landed.Name) + ".", nil
}
