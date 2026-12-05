package migrate

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a user asks of a source: which setup, which of it, and how
type Ask struct {
	// Name of the source
	Source string
	// Where to read, the first place found when empty, none for a reply pasted
	Place string
	// Reply pasted, for a source that takes one
	Text string
	// Options taken that are off unless taken, and options left, by id
	With, Without []string
	// Which preset of the source applies, its options taken in place of those on by default
	Preset string
	// What the user gave, each value by name, such as the folder OpenClaw's workspace instructions go to
	Values map[string]string
	// Which pieces of the setup are taken, every one when none, such as the bots of a Grok Bot export
	Parts []string
	// Whether keys, tokens and passwords come too
	Keys bool
	// How a conflict is settled unless the thing is settled on its own: kept when empty
	Settle Settle
	// Things taken or left, and how each conflict is settled, by key, over what the rest says
	Choices map[string]Choice
	// Profile made for the setup, which it all comes into. The profile of the settings when empty
	Into string
	// Goes on while the program runs
	Anyway bool
}

// What the user said of one thing of a plan
type Choice struct {
	Take   bool
	Settle Settle
}

// What an earlier import of the same source and place did with a thing
type Again int

const (
	// It was never seen
	First Again = iota
	// It came, and it is the same at its source since
	Unchanged
	// It came, and it changed at its source since while what the import left here did not: it comes again over that
	Changed
	// It came, and it changed at its source and here since: a conflict
	Edited
	// The user left it
	Dropped
)

// A thing of a plan: what it is, how it fits, what an earlier import did with it, and whether and how it comes
type Item struct {
	Thing Thing
	Fit   Fit
	Again Again
	Take  bool
	// How it lands when it differs from what the profile holds
	Settle Settle
}

// What an import would do
type Plan struct {
	Source Source
	Place  Place
	// Which profile it comes into, and whether that profile is made for it
	Profile string
	Made    bool
	Items   []Item
	// Sentences said above the things, and what of the setup has no place here
	Notes, Left []string
	// Processes of the program running now
	Running []string
	// Import of the same source and place this one follows, empty for the first
	After string
	// What the plan would do, summed up, which an import checks again before it writes
	Digest string
}

// Items the plan takes in
func (p Plan) Taken() []Item {
	var out []Item
	for _, item := range p.Items {
		if item.Comes() {
			out = append(out, item)
		}
	}
	return out
}

// Whether the item comes in: taken, and settled otherwise than kept where it differs from what the profile holds
func (i Item) Comes() bool {
	if !i.Take || i.Fit.State == Refused || i.Fit.State == Same {
		return false
	}
	return i.Fit.State != Differs && i.Again != Edited || i.Settle != Keep && i.Settle != ""
}

// Settle the item lands with: none for one the profile holds nothing of, as settled for one that differs
func (i Item) Landing() Settle {
	if i.Fit.State == Fresh {
		return ""
	}
	return cmp.Or(i.Settle, Replace)
}

// Finds the source the ask names, refused with the names icebath knows when there is none of its name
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
		return Source{}, fmt.Errorf("Give the program to import: %s.", strs.Or(names))
	}
	return Source{}, fmt.Errorf("icebath can't bring in a program named %s. It knows %s.", name, strs.Or(names))
}

// Finds where the ask reads: the place it names, the reply it pasted, otherwise the first place the source finds
func place(source Source, cfg *config.Config, ask Ask) (Place, error) {
	if source.Pasted && strings.TrimSpace(ask.Text) != "" {
		return Place{Label: "the reply you pasted"}, nil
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
			return Place{}, fmt.Errorf("There is nothing at %s.", ask.Place)
		}
		return Place{Path: path, Label: filepath.Clean(path)}, nil
	}
	if len(found) == 0 {
		if source.Pasted {
			return Place{}, fmt.Errorf("No %s export was found on this computer. Get one by giving it the prompt from /migrate prompt %s, then "+
				"paste its reply on the Migrate page or save it in Downloads.", source.Title, source.Name)
		}
		return Place{}, fmt.Errorf("No %s setup was found on this computer.", source.Title)
	}
	return found[0], nil
}

// The settings of the profile the ask brings the setup into: the one of the settings, otherwise the one it names to make
func (m *Migrate) target(cfg *config.Config, ask Ask) (*config.Config, bool, error) {
	into := strings.ToLower(strings.TrimSpace(ask.Into))
	if into == "" || into == cfg.Profile() {
		return cfg, false, nil
	}
	if !config.Named(into) {
		return nil, false, fmt.Errorf("%q is not a valid profile name. Use lower case letters, digits, dashes and underscores.", ask.Into)
	}
	return cfg.In(into), !cfg.Exists(into), nil
}

// Whether the option comes as the ask takes options: the preset's, otherwise those on unless left and those off when taken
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

// Plans bringing in what the source holds at the place the ask names into the profile of the settings, or the one it makes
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
		return Plan{}, fmt.Errorf("%s has no preset named %s. It has %s.", source.Title, ask.Preset, strs.Or(names))
	}
	for _, id := range append(slices.Clone(ask.With), ask.Without...) {
		if _, ok := source.Option(id); !ok {
			return Plan{}, fmt.Errorf("%s has no part named %s. Its parts are %s.", source.Title, id, strs.Or(optionIDs(source)))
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
	setup, err := source.Read(ctx, cfg, at, ask)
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

// Every option id of the source
func optionIDs(source Source) []string {
	var out []string
	for _, option := range source.Options {
		out = append(out, option.ID)
	}
	return out
}

// One thing of a plan: how it fits as the feature taking it says, what an earlier import did with it, and whether and how it comes by what
// the ask says, what the user chose last time, and what the user chose of it now
func (m *Migrate) item(ctx context.Context, cfg *config.Config, source Source, ask Ask, thing Thing, standing map[string]Held) Item {
	// A server comes without the values of its secrets unless keys come, which the user fills in on its page
	if server, ok := thing.Value.(Server); ok && !ask.Keys && len(server.Secrets)+len(server.SecretHeaders) > 0 {
		thing.Value = server.Bare()
		thing.Note = strings.TrimSpace(thing.Note + " Its " + strs.Count(len(server.Secrets)+len(server.SecretHeaders), "secret") +
			" are only imported with keys. Without keys, enter each one on the server's page.")
	}
	item := Item{Thing: thing, Settle: cmp.Or(ask.Settle, Keep)}
	lander, ok := m.lander(thing.Kind())
	switch {
	case !ok:
		item.Fit = Fit{State: Refused, Why: "This build can't import " + strings.ToLower(thing.Kind().Title()) + "."}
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
			// What the import left is held as it left it, or, for a kind that only adds, nothing of it is compared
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
		// Nothing to do, or the user left it last time: it comes only when they take it now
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
	}
	return item
}

// What the lander says of the thing, a panic of it said as the thing refused rather than ending the plan
func guarded(ctx context.Context, cfg *config.Config, lander Lander, thing Thing) (fit Fit) {
	defer func() {
		if r := recover(); r != nil {
			fit = Fit{State: Refused, Why: fmt.Sprintf("icebath failed to look at it: %v.", r)}
		}
	}()
	return lander.Plan(ctx, cfg, thing)
}

// Sums up what the plan would do: each thing, how it fits and whether and how it comes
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
	// By key, as a source may list things of one kind in another order each time it is read, such as those of a table of names, and the
	// same plan must sum up the same
	slices.SortFunc(lines, func(a, b line) int { return strings.Compare(a.Key, b.Key) })
	return Digest(struct {
		Source, Place, Profile string
		Lines                  []line
	}{p.Source.Name, p.Place.Path, p.Profile, lines})
}
