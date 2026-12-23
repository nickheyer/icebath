package migrate

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Ask specifies what to import from a source and how to handle options and conflicts.
type Ask struct {
	// Source identifier.
	Source string
	// Source path; defaults to the first discovered location, or empty for pasted input.
	Place string
	// Pasted export text for sources that support it.
	Text string
	// Option IDs to explicitly enable or exclude.
	With, Without []string
	// Preset name overriding the source's default options.
	Preset string
	// User-supplied field values keyed by field name.
	Values map[string]string
	// Sub-parts to include (for example, specific bots), or all if empty.
	Parts []string
	// Whether to import secrets such as keys, tokens, and passwords.
	Keys bool
	// Default conflict resolution; defaults to Keep when empty.
	Settle Settle
	// Per-item overrides keyed by item key.
	Choices map[string]Choice
	// Target profile to create and import into; defaults to the active profile.
	Into string
	// Force import even while the source application is running.
	Anyway bool
	// Elsewhere is set for a caller that may not read or write the files of the computer that runs icebath (one that is not server.Here):
	// it imports only an export it pastes, and every item that names a folder or file of that computer, such as a skill folder an export
	// lists, is refused.
	Elsewhere bool
}

// Choice overrides inclusion and conflict resolution for a single plan item.
type Choice struct {
	Take   bool
	Settle Settle
}

// Again describes how an item relates to a previous import from the same source.
type Again int

const (
	// Never imported before.
	First Again = iota
	// Imported previously and unchanged at the source.
	Unchanged
	// Imported previously, updated at the source, and untouched locally.
	Changed
	// Imported previously and modified in both places.
	Edited
	// Skipped in the previous import.
	Dropped
)

// Item pairs a source Thing with its profile Fit, prior-import status, and import decision.
type Item struct {
	Thing Thing
	Fit   Fit
	Again Again
	Take  bool
	// Conflict resolution to apply if the item differs locally.
	Settle Settle
}

// Plan previews the items, conflicts, and notes for an import.
type Plan struct {
	Source Source
	Place  Place
	// Target profile name and whether it will be created.
	Profile string
	Made    bool
	Items   []Item
	// Advisory notes and unsupported items excluded from import.
	Notes, Left []string
	// Running source application processes.
	Running []string
	// Previous import ID for this source and location, or empty if first.
	After string
	// Plan digest used to detect changes before applying.
	Digest string
}

// Taken returns the plan items selected for import.
func (p Plan) Taken() []Item {
	var out []Item
	for _, item := range p.Items {
		if item.Comes() {
			out = append(out, item)
		}
	}
	return out
}

// Comes reports whether the item will actually be written during import.
func (i Item) Comes() bool {
	if !i.Take || i.Fit.State == Refused || i.Fit.State == Same {
		return false
	}
	return i.Fit.State != Differs && i.Again != Edited || i.Settle != Keep && i.Settle != ""
}

// Landing returns the effective conflict resolution for the item.
func (i Item) Landing() Settle {
	if i.Fit.State == Fresh {
		return ""
	}
	return cmp.Or(i.Settle, Replace)
}

// Looks up a source by name or returns an error listing valid sources.
func (m *Migrate) source(name string) (Source, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if source, ok := m.Source(name); ok {
		return source, nil
	}
	var names []string
	for _, source := range m.Sources() {
		names = append(names, source.Name)
	}
	if name == "" {
		return Source{}, fmt.Errorf("Specify a program to import: %s.", strs.Or(names))
	}
	return Source{}, fmt.Errorf("Unknown program %s. Supported programs: %s.", name, strs.Or(names))
}

// Resolves the source location from pasted text, explicit path, or auto-discovery.
func place(source Source, cfg *config.Config, ask Ask) (Place, error) {
	if source.Pasted && strings.TrimSpace(ask.Text) != "" {
		return Place{Label: "pasted input"}, nil
	}
	found := source.Find(cfg)
	if path := strings.TrimSpace(ask.Place); path != "" {
		path = fsx.ExpandFrom(path, cfg.Getenv)
		for _, p := range found {
			if samePlace(p.Path, path) {
				return p, nil
			}
		}
		if !fsx.Exists(path) {
			return Place{}, fmt.Errorf("Path %s does not exist.", ask.Place)
		}
		return Place{Path: path, Label: filepath.Clean(path)}, nil
	}
	if len(found) == 0 {
		if source.Pasted {
			return Place{}, fmt.Errorf("No %s export found. Run /migrate prompt %s to get the export prompt, then "+
				"paste the reply with /migrate paste %s or save it to Downloads.", source.Title, source.Name, source.Name)
		}
		return Place{}, fmt.Errorf("No %s configuration found.", source.Title)
	}
	return found[0], nil
}

// Resolves the target profile config and whether the profile must be created.
func (m *Migrate) target(cfg *config.Config, ask Ask) (*config.Config, bool, error) {
	into := strings.ToLower(strings.TrimSpace(ask.Into))
	if into == "" || into == cfg.Profile() {
		return cfg, false, nil
	}
	if !config.Named(into) {
		return nil, false, fmt.Errorf("%q is not a valid profile name. Use lowercase letters, digits, dashes, and underscores.", ask.Into)
	}
	return cfg.In(into), !cfg.Exists(into), nil
}

// Reports whether option id is enabled by ask's preset, overrides, and defaults.
func taking(source Source, ask Ask, id string) bool {
	if id == "" {
		return true
	}
	if slices.Contains(ask.Without, id) {
		return false
	}
	if slices.Contains(ask.With, id) {
		return true
	}
	if ask.Preset != "" {
		if at := slices.IndexFunc(source.Presets, func(p Preset) bool { return p.Name == ask.Preset }); at >= 0 {
			return slices.Contains(source.Presets[at].Options, id)
		}
	}
	option, ok := source.Option(id)
	return !ok || !option.Off
}

// effectiveAsk expands ask.Preset into With/Without for source.Read callers that inspect option choices directly.
func effectiveAsk(source Source, ask Ask) Ask {
	if ask.Preset == "" {
		return ask
	}
	resolved := ask
	resolved.With = slices.Clone(ask.With)
	resolved.Without = slices.Clone(ask.Without)
	for _, option := range source.Options {
		if taking(source, ask, option.ID) {
			if !slices.Contains(resolved.With, option.ID) {
				resolved.With = append(resolved.With, option.ID)
			}
		} else if !slices.Contains(resolved.Without, option.ID) {
			resolved.Without = append(resolved.Without, option.ID)
		}
	}
	return resolved
}

// Plan builds an import preview for ask against cfg without modifying any state.
func (m *Migrate) Plan(ctx context.Context, cfg *config.Config, ask Ask) (Plan, error) {
	source, err := m.source(ask.Source)
	if err != nil {
		return Plan{}, err
	}
	if ask.Preset != "" && !slices.ContainsFunc(source.Presets, func(p Preset) bool { return p.Name == ask.Preset }) {
		var names []string
		for _, p := range source.Presets {
			names = append(names, p.Name)
		}
		if len(names) == 0 {
			return Plan{}, fmt.Errorf("%s has no presets.", source.Title)
		}
		return Plan{}, fmt.Errorf("%s has no preset named %s. Available presets: %s.", source.Title, ask.Preset, strs.Or(names))
	}
	for _, id := range append(slices.Clone(ask.With), ask.Without...) {
		if _, ok := source.Option(id); !ok {
			return Plan{}, fmt.Errorf("%s has no option named %s. Available options: %s.", source.Title, id, strs.Or(optionIDs(source)))
		}
	}
	at, err := place(source, cfg, ask)
	if err != nil {
		return Plan{}, err
	}
	into, made, err := m.target(cfg, ask)
	if err != nil {
		return Plan{}, err
	}
	setup, err := source.Read(ctx, cfg, at, effectiveAsk(source, ask))
	if err != nil {
		return Plan{}, err
	}
	record, err := Read(into)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Source: source, Place: at, Profile: into.Profile(), Made: made, Notes: setup.Notes, Left: setup.Left}
	if source.Running != nil {
		plan.Running = source.Running(ctx)
	}
	if last, ok := record.Last(source.Name, at.Path); ok {
		plan.After = last.ID
	}
	standing := record.Standing(source.Name, at.Path)
	seen := map[string]bool{}
	for _, thing := range setup.Things {
		if thing.Value == nil || seen[thing.Key] {
			continue
		}
		seen[thing.Key] = true
		plan.Items = append(plan.Items, m.item(ctx, into, source, ask, thing, standing))
	}
	slices.SortStableFunc(plan.Items, func(a, b Item) int { return a.Thing.Kind().place() - b.Thing.Kind().place() })
	plan.Digest = plan.digest()
	return plan, nil
}

// Returns all option IDs defined on source.
func optionIDs(source Source) []string {
	var out []string
	for _, option := range source.Options {
		out = append(out, option.ID)
	}
	return out
}

// Evaluates a single item against the target profile, import history, and user choices.
func (m *Migrate) item(ctx context.Context, cfg *config.Config, source Source, ask Ask, thing Thing, standing map[string]Held) Item {
	// Strip server secret values unless keys are included; users can supply them later.
	if server, ok := thing.Value.(Server); ok && !ask.Keys && len(server.Secrets)+len(server.SecretHeaders) > 0 {
		thing.Value = server.Bare()
		thing.Note = strings.TrimSpace(thing.Note + " Includes " + strs.Count(len(server.Secrets)+len(server.SecretHeaders), "secret") +
			" that the import brings only with --keys in /migrate plan or /migrate run. Otherwise set each with /mcp value <NAME> <value>.")
	}
	item := Item{Thing: thing, Settle: cmp.Or(ask.Settle, Keep)}
	lander, ok := m.lander(thing.Kind())
	switch {
	case !ok:
		item.Fit = Fit{State: Refused, Why: "This build does not support importing " + strings.ToLower(thing.Kind().Title()) + "."}
	case ask.Elsewhere && Located(thing.Value) != "":
		// Checked before the lander, which would already read the path to plan the item.
		item.Fit = Fit{State: Refused, Why: Located(thing.Value) + " is on the computer that runs icebath, which only an icebath client " +
			"there can import from."}
	default:
		item.Fit = guarded(ctx, cfg, lander, thing)
	}
	if held, ok := standing[thing.Key]; ok {
		switch {
		case held.Left:
			item.Again = Dropped
		case held.Landed == nil:
		case held.Digest == thing.Sum():
			item.Again = Unchanged
		case item.Fit.Digest == held.Landed.Digest:
			// Local state still matches what the previous import wrote (or append-only).
			item.Again = Changed
		default:
			item.Again = Edited
		}
	}
	item.Take = taking(source, ask, thing.Option) && (len(ask.Parts) == 0 || thing.Part == "" || slices.Contains(ask.Parts, thing.Part))
	switch {
	case thing.Secret && !ask.Keys, item.Fit.Ask != "":
		item.Take = false
	case item.Again == Unchanged, item.Again == Dropped:
		// Unchanged or previously skipped items remain unselected unless explicitly chosen.
		item.Take = false
	case item.Again == Changed:
		item.Settle = Replace
	case item.Again == Edited:
		item.Settle = Keep
	}
	if item.Fit.State == Differs && item.Settle != Keep && !slices.Contains(item.Fit.Settles, item.Settle) {
		item.Settle = Keep
	}
	if choice, ok := ask.Choices[thing.Key]; ok {
		item.Take = choice.Take
		if choice.Settle != "" && (choice.Settle == Keep || slices.Contains(item.Fit.Settles, choice.Settle) || item.Again == Changed ||
			item.Again == Edited && choice.Settle == Replace) {
			item.Settle = choice.Settle
		}
		// Taking an item that conflicts with the profile while it keeps the profile's value would import nothing, so it takes the
		// first resolution the item offers, as Ask.Take does.
		if choice.Take && item.conflicts() && (choice.Settle == "" || choice.Settle == Keep) {
			item.Settle = item.firstSettle()
		}
	}
	// A secret comes only with keys included, whatever chose the item.
	if item.Take && thing.Secret && !ask.Keys {
		item.Take = false
		item.Thing.Note = strings.TrimSpace(item.Thing.Note + " It holds a secret, so the import brings it only with --keys in /migrate " +
			"plan or /migrate run, or once a take of it in the plan turns keys on.")
	}
	return item
}

// Evaluates lander.Plan for thing, converting panics into a Refused fit.
func guarded(ctx context.Context, cfg *config.Config, lander Lander, thing Thing) (fit Fit) {
	defer func() {
		if r := recover(); r != nil {
			fit = Fit{State: Refused, Why: fmt.Sprintf("Failed to inspect item: %v.", r)}
		}
	}()
	return lander.Plan(ctx, cfg, thing)
}

// Computes a deterministic plan digest from the target and item actions.
func (p Plan) digest() string {
	type line struct {
		Key, Sum, Digest string
		State            State
		Take             bool
		Settle           Settle
	}
	var lines []line
	for _, item := range p.Items {
		lines = append(lines, line{Key: item.Thing.Key, Sum: item.Thing.Sum(), Digest: item.Fit.Digest, State: item.Fit.State, Take: item.Take,
			Settle: item.Settle})
	}
	// Sort by key so map iteration order in sources does not alter the digest.
	slices.SortFunc(lines, func(a, b line) int { return strings.Compare(a.Key, b.Key) })
	return Digest(struct {
		Source, Place, Profile string
		Lines                  []line
	}{p.Source.Name, p.Place.Path, p.Profile, lines})
}
