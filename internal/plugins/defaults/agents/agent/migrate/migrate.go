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

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	providers *provider.Registry
	resolve   Resolve
	guards    *tools.Registry
}

// Resolve maps a source model name to a listed model ID for the given profile provider.
type Resolve func(ctx context.Context, cfg *config.Config, provider, written string) (id string, ok bool)

// Register adds migration landers for models, SOUL.md identity, and folder instruction files.
func Register(registry *migrate.Registry, providers *provider.Registry, resolve Resolve, guards *tools.Registry) {
	l := landers{providers: providers, resolve: resolve, guards: guards}
	registry.Register(migrate.Landers{
		{Kind: migrate.Model{}.Kind(), Plan: l.planModel, Land: l.landModel, Undo: l.undoModel},
		{Kind: migrate.Identity{}.Kind(), Plan: l.planIdentity, Land: l.landIdentity, Undo: l.undoFile},
		{Kind: migrate.Instructions{}.Kind(), Plan: l.planInstructions, Land: l.landInstructions, Undo: l.undoFile},
	})
}

// provider resolves a configured provider instance ID or matching provider Spec for name.
func (l landers) provider(cfg *config.Config, name string) (string, provider.Spec, string) {
	instances := l.providers.Instances(cfg)
	if name == "" {
		if current := cfg.GetString(agentconfig.Provider); current != "" {
			return current, provider.Spec{}, ""
		}
		if len(instances) > 0 {
			return instances[0].ID, provider.Spec{}, ""
		}
		return "", provider.Spec{}, "No provider specified, and the profile has no configured provider yet."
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
	return "", provider.Spec{}, "The profile has no provider " + name + ", and icebath has no built-in provider with that name."
}

// Match finds the best catalog model ID for written: exact match, unique chat substring, or newest dated chat match.
func Match(rows []provider.Facts, written string) (string, bool) {
	written = strings.TrimSpace(written)
	if written == "" {
		return "", false
	}
	if row, ok := models.Find(rows, written); ok {
		return row.ID, true
	}
	lower := strings.ToLower(written)
	var matched []provider.Facts
	for _, row := range rows {
		if row.Chat() && strings.Contains(strings.ToLower(row.ID), lower) {
			matched = append(matched, row)
		}
	}
	// Prefer non-deprecated models when both active and deprecated models match.
	if served := slices.DeleteFunc(slices.Clone(matched), func(row provider.Facts) bool { return row.Deprecated }); len(served) > 0 {
		matched = served
	}
	switch len(matched) {
	case 0:
		return "", false
	case 1:
		return matched[0].ID, true
	}
	newest := -1
	for i, row := range matched {
		if !row.Released.IsZero() && (newest < 0 || row.Released.After(matched[newest].Released)) {
			newest = i
		}
	}
	if newest < 0 {
		return "", false
	}
	return matched[newest].ID, true
}

// Listed returns a Resolve function backed by the live provider catalog.
func Listed(providers *provider.Registry, creds *credentials.Registry, catalog *models.Registry) Resolve {
	return func(ctx context.Context, cfg *config.Config, id, written string) (string, bool) {
		instance, ok := providers.Instance(cfg, id)
		if !ok {
			return "", false
		}
		route, err := creds.Route(ctx, instance, "", nil)
		if err != nil {
			return "", false
		}
		rows, ok := catalog.Host().Listing(ctx, cfg, route, false)
		if !ok {
			return "", false
		}
		return Match(rows, written)
	}
}

// unlisted formats a warning note when a model name cannot be matched against the provider catalog.
func unlisted(name, provider string) string {
	return provider + " could not be listed, or does not list a model matching " + name + ", so the name is preserved as written. Pick the model " +
		"with /model once the provider is connected."
}

// listed resolves name against the provider catalog, returning the original name with a note if unresolved.
func (l landers) listed(ctx context.Context, cfg *config.Config, id string, spec provider.Spec, name string) (string, string) {
	title := strs.Filled(spec.DisplayName, spec.Name)
	if id != "" {
		if instance, ok := l.providers.Instance(cfg, id); ok {
			title = instance.Label()
		}
		if l.resolve != nil {
			if listed, ok := l.resolve(ctx, cfg, id, name); ok {
				return listed, ""
			}
		}
	}
	return name, unlisted(name, strs.Filled(title, id))
}

// keys returns the config keys for the imported model's provider and model.
func keys(v migrate.Model) (string, string) {
	if v.Task == "" {
		return agentconfig.Provider, agentconfig.Model
	}
	at := auxiliaryconfig.Key + "." + v.Task + "."
	return at + auxiliaryconfig.Provider, at + auxiliaryconfig.Model
}

// sets builds key-value config updates for an imported model and optional agent settings.
func sets(v migrate.Model, provider string) [][2]any {
	var out [][2]any
	if strings.TrimSpace(v.Name) != "" {
		providerKey, modelKey := keys(v)
		out = append(out, [2]any{providerKey, provider}, [2]any{modelKey, v.Name})
	}
	if v.Task != "" {
		return out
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

// landing returns the provider value to write: id, or auxiliaryconfig.Main when a helper uses the agent's provider.
func landing(cfg *config.Config, v migrate.Model, id string) string {
	if v.Task != "" && (v.Provider == "" || id == cfg.GetString(agentconfig.Provider)) {
		return auxiliaryconfig.Main
	}
	return id
}

// subject returns the action summary prefix for an imported model.
func subject(v migrate.Model) string {
	if v.Task == "" {
		return "The agent answers"
	}
	return "The " + v.Task + " helper answers"
}

// holding computes a digest of the current config values for keys.
func holding(cfg *config.Config, keys []string) string {
	values := map[string]any{}
	for _, key := range keys {
		values[key] = cfg.Get(key)
	}
	return migrate.Digest(values)
}

// keysOf extracts config keys from change pairs in order.
func keysOf(changes [][2]any) []string {
	var out []string
	for _, change := range changes {
		out = append(out, change[0].(string))
	}
	return out
}

// named formats provider and model for display.
func named(provider, model string) string {
	if provider == "" {
		return model
	}
	return provider + " / " + model
}

// besides formats non-model agent settings (effort, max turns, run budget) as prose fragments.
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

func (l landers) planModel(ctx context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Model)
	more := besides(v)
	if strings.TrimSpace(v.Name) == "" {
		if len(more) == 0 || v.Task != "" {
			return migrate.Fit{State: migrate.Refused, Why: "No model name or agent settings provided."}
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
			fit.State, fit.Held, fit.Settles = migrate.Differs, "the profile already configures how the agent answers", []migrate.Settle{migrate.Replace}
		default:
			fit.State = migrate.Fresh
		}
		return fit
	}
	id, spec, why := l.provider(cfg, v.Provider)
	if why != "" {
		return migrate.Fit{State: migrate.Refused, Why: why}
	}
	name, note := l.listed(ctx, cfg, id, spec, v.Name)
	v.Name = name
	_, modelKey := keys(v)
	held := current(cfg, v)
	fit := migrate.Fit{To: "Model", Digest: holding(cfg, keysOf(sets(v, landing(cfg, v, id))))}
	target := named(landing(cfg, v, id), v.Name)
	var notes []string
	if id == "" {
		target = named(strs.Filled(spec.DisplayName, spec.Name), v.Name)
		notes = append(notes, "Requires the "+strs.Filled(spec.DisplayName, spec.Name)+" provider (included in this import or added on "+
			"the Providers page).")
	}
	if note != "" {
		notes = append(notes, note)
	}
	fit.Note = strings.Join(notes, " ")
	lead := subject(v)
	switch {
	case id != "" && held == target && (v.Effort == "" || cfg.GetString(agentconfig.ReasoningEffort) == v.Effort):
		fit.State, fit.Does = migrate.Same, lead+" with "+target+" already"
	case cfg.Holds(modelKey):
		fit.State, fit.Held, fit.Settles = migrate.Differs, strings.ToLower(lead[:1])+lead[1:]+" with "+held, []migrate.Settle{migrate.Replace}
		fit.Does = lead + " with " + target
	default:
		fit.State, fit.Does = migrate.Fresh, lead+" with "+target
	}
	if len(more) > 0 && v.Task == "" {
		fit.Does += ", " + strs.And(more)
	}
	return fit
}

func (l landers) landModel(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Model)
	id, note := "", ""
	if strings.TrimSpace(v.Name) != "" {
		found, spec, why := l.provider(cfg, v.Provider)
		switch {
		case why != "":
			return migrate.Landed{}, errors.New(why)
		case found == "":
			return migrate.Landed{}, fmt.Errorf("The profile has no %s provider. Add the provider on the Providers page, then import this again.",
				strs.Filled(spec.DisplayName, spec.Name))
		}
		id = landing(cfg, v, found)
		v.Name, note = l.listed(ctx, cfg, found, spec, v.Name)
	}
	changes := sets(v, id)
	parts := keysOf(changes)
	before := map[string]any{}
	for _, key := range parts {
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
	said := subject(v)
	if id != "" {
		said += " with " + current(cfg, v)
		if more := besides(v); len(more) > 0 && v.Task == "" {
			said += ", " + strs.And(more)
		}
	} else {
		said += " " + strs.And(besides(v))
	}
	said += "."
	if note != "" {
		said += " " + note
	}
	_, modelKey := keys(v)
	return migrate.Landed{Did: migrate.Replaced, Name: modelKey, Before: before, Parts: parts, Digest: holding(cfg, parts), Said: said}, nil
}

// current formats the active provider and model configured for v.
func current(cfg *config.Config, v migrate.Model) string {
	providerKey, modelKey := keys(v)
	return named(cfg.GetString(providerKey), cfg.GetString(modelKey))
}

// undoModel restores prior model settings if they have not been modified since import.
func (l landers) undoModel(_ context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	if holding(cfg, landed.Parts) != landed.Digest {
		return "Agent settings changed after the import, so they were left unchanged.", nil
	}
	before, _ := landed.Before.(map[string]any)
	for _, key := range landed.Parts {
		if err := cfg.Change(key, before[key]); err != nil {
			return "", err
		}
	}
	v := migrate.Model{}
	if prefix := auxiliaryconfig.Key + "."; strings.HasPrefix(landed.Name, prefix) {
		v.Task = strings.TrimSuffix(strings.TrimPrefix(landed.Name, prefix), "."+auxiliaryconfig.Model)
	}
	return subject(v) + " with " + current(cfg, v) + " again, as before the import.", nil
}

// soul returns the path to the active profile's SOUL.md file.
func soul(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "SOUL.md")
}

// read returns the file contents and whether the file exists.
func read(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// identityText formats an Identity with a markdown heading if needed.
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
		return migrate.Fit{State: migrate.Refused, Why: "Identity content is empty."}
	}
	path := soul(cfg)
	held, there := read(path)
	fit := migrate.Fit{To: fsx.Tilde(path), Digest: migrate.Digest(held)}
	switch {
	case there && strings.Contains(held, strings.TrimSpace(v.Text)):
		fit.State, fit.Does = migrate.Same, "SOUL.md already contains this identity"
	case !there || strings.TrimSpace(held) == "" || strings.TrimSpace(held) == strings.TrimSpace(provider.Persona):
		fit.State, fit.Does = migrate.Fresh, "Writes agent identity to SOUL.md, replacing the default identity"
	default:
		fit.State, fit.Held = migrate.Differs, "SOUL.md has custom content"
		fit.Does, fit.Settles = "Writes agent identity to SOUL.md", []migrate.Settle{migrate.Replace, migrate.Merge}
	}
	return fit
}

func (l landers) landIdentity(_ context.Context, cfg *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Identity)
	return write(soul(cfg), soul(cfg), identityText(v), settle, 0o600, "SOUL.md")
}

// instructions returns the target path for an instruction file within its folder.
func instructions(v migrate.Instructions) string {
	return filepath.Join(fsx.ExpandHome(v.Folder), filepath.Base(v.Name))
}

// admitted resolves symlinks and checks whether the instruction file is inside the project and readable by tools.
func (l landers) admitted(cfg *config.Config, v migrate.Instructions) (string, bool) {
	path := instructions(v)
	if !fsx.Lexists(path) {
		return path, true
	}
	return agentprompt.Admitted(cfg, l.guards, fsx.ExpandHome(v.Folder), path)
}

func (l landers) planInstructions(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Instructions)
	if strings.TrimSpace(v.Folder) == "" {
		return migrate.Fit{State: migrate.Refused, Why: "Specify a target folder for the import."}
	}
	if !fsx.IsDir(fsx.ExpandHome(v.Folder)) {
		return migrate.Fit{State: migrate.Refused, Why: "Folder " + v.Folder + " does not exist."}
	}
	path := instructions(v)
	target, ok := l.admitted(cfg, v)
	if !ok {
		return migrate.Fit{State: migrate.Refused, To: fsx.Tilde(path), Why: v.Name + " points outside the project or to a protected file, so " +
			"the import skipped it."}
	}
	held, there := read(target)
	fit := migrate.Fit{To: fsx.Tilde(path), Digest: migrate.Digest(held)}
	switch {
	case there && strings.TrimSpace(held) == strings.TrimSpace(v.Text):
		fit.State, fit.Does = migrate.Same, v.Name+" already matches"
	case !there:
		fit.State, fit.Does = migrate.Fresh, "Writes "+v.Name+" for the agent to read in that folder"
	default:
		fit.State, fit.Held = migrate.Differs, v.Name+" has different content"
		fit.Does, fit.Settles = "Writes "+v.Name+" there", []migrate.Settle{migrate.Replace, migrate.Merge}
	}
	return fit
}

func (l landers) landInstructions(_ context.Context, cfg *config.Config, thing migrate.Thing, settle migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Instructions)
	target, ok := l.admitted(cfg, v)
	if !ok {
		return migrate.Landed{}, errors.New(v.Name + " in " + v.Folder + " points outside the project or to a protected file, so " +
			"the import skipped it.")
	}
	return write(instructions(v), target, strings.TrimSpace(v.Text)+"\n", settle, 0o644, v.Name)
}

// write replaces or appends text at path, reading prior content from from for undo tracking.
func write(path, from, text string, settle migrate.Settle, perm os.FileMode, name string) (migrate.Landed, error) {
	held, there := read(from)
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

// undoFile restores or removes an imported file unless it was modified after import.
func (l landers) undoFile(_ context.Context, _ *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	held, there := read(landed.Name)
	if !there {
		return fsx.Tilde(landed.Name) + " was already removed.", nil
	}
	if migrate.Digest(held) != landed.Digest {
		return fsx.Tilde(landed.Name) + " changed after the import, so it was left unchanged.", nil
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
