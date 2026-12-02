package secrets

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a store stands for a profile
type State struct {
	On bool
	// What keeps it from filling anything, in the few words a row says, such as Needs a token, and as the sentence its page opens on; empty
	// when nothing does
	Needs, Lacks string
	// Variables it fills: those bound to its references for a store that fills named ones, those its last fetch set for one that fills all
	// it holds
	Fills int
	// Variable of the credential it signs in with as its setting is written, every ${NAME} kept, and whether the profile holds one, for a
	// store that has one
	TokenEnv string
	TokenSet bool
}

// Store that says what it lacks to fill anything besides what the settings it fetches with hold, such as its program or a sign-in
type Needer interface {
	// What keeps it from working for the profile, in a few words and as a sentence; empty when nothing does. A slow question it asks, such as
	// whether its program is signed in, may be answered as it was a moment ago, and is asked again when the fetch is fresh
	Needs(ctx context.Context, fetch Fetch) (short, sentence string)
}

// How the store stands for the profile: on or off, what it lacks, how many variables it fills, and its credential
func (h *Secrets) State(ctx context.Context, cfg *config.Config, source Source) State {
	plain := cfg.Plain()
	state := h.standing(ctx, cfg, plain, h.unscoped(plain, gaps(plain)), source, false)
	if !state.On {
		return state
	}
	return settled(source.Spec(), state, h.Report(cfg))
}

// Every store of the profile in the order they are asked with how each stands, and the report of the pass over them that pass makes, such
// as Report or Reset. The pass and what each store lacks are asked side by side, the variables the profile has without its stores read once
// for all of them; fresh has every store ask again what it would otherwise keep of how it stands
func (h *Secrets) States(ctx context.Context, cfg *config.Config, fresh bool, pass func() Report) ([]Source, []State, Report) {
	asked := h.Asked(cfg)
	plain := cfg.Plain()
	env := h.unscoped(plain, gaps(plain))
	states := make([]State, len(asked))
	var asking sync.WaitGroup
	for i, source := range asked {
		asking.Go(func() { states[i] = h.standing(ctx, cfg, plain, env, source, fresh) })
	}
	report := pass()
	asking.Wait()
	for i, source := range asked {
		if states[i].On {
			states[i] = settled(source.Spec(), states[i], report)
		}
	}
	return asked, states, report
}

// How the store stands before what the last pass over the stores did: on or off, its credential, what it says it lacks and the variables
// bound to its references, env being the variables the profile has without its stores, which the store reads a copy of
func (h *Secrets) standing(ctx context.Context, cfg, plain *config.Config, env map[string]string, source Source, fresh bool) State {
	spec := source.Spec()
	state := State{On: h.Enabled(cfg, spec.Name)}
	if spec.TokenSetting != "" || spec.TokenEnv != "" {
		state.TokenEnv = h.WrittenTokenEnv(cfg, spec)
		state.TokenSet = strings.TrimSpace(env[h.TokenEnv(cfg, spec)]) != ""
	}
	if needer, ok := source.(Needer); ok {
		state.Needs, state.Lacks = needer.Needs(ctx, Fetch{Config: plain, Env: maps.Clone(env), Fresh: fresh})
	}
	if spec.Shape == Mapped {
		state.Fills = len(valid(spec, h.Bindings(cfg, spec.Name)))
	}
	return state
}

// State of a store that is on with what the pass did for it: the variables a store that fills every one it holds set, and its failure when
// nothing else keeps it from working
func settled(spec Spec, state State, report Report) State {
	for _, done := range report.Sources {
		if done.Name != spec.Name {
			continue
		}
		if spec.Shape == Bulk {
			state.Fills = len(done.Applied)
		}
		if done.Result.Error != "" && state.Needs == "" {
			state.Needs, state.Lacks = "Failed", "Its last fetch failed. "+strs.Sentence(done.Result.Error)
		}
	}
	return state
}

// Variables a store that fills named ones binds to its references, each named as it is written and its reference as it is read, every
// ${NAME} in it standing for the variable it names: what a fetch asks the store for
func (h *Secrets) Bindings(cfg *config.Config, name string) map[string]string {
	out := boundTo(cfg.Get(secretsconfig.Of(name, secretsconfig.Env)))
	for variable, reference := range out {
		out[variable] = strings.TrimSpace(reference)
	}
	return out
}

// Variables a store that fills named ones binds to its references, each reference exactly as a person wrote it, every ${NAME} kept: what a
// person is shown of them and what a change of one starts from, so one sent back as it is shown is the one the settings file holds
func (h *Secrets) WrittenBindings(cfg *config.Config, name string) map[string]string {
	return boundTo(cfg.Written(secretsconfig.Of(name, secretsconfig.Env)))
}

// References of a table of variables as text
func boundTo(value any) map[string]string {
	out := map[string]string{}
	table, _ := value.(map[string]any)
	for variable, value := range table {
		text, ok := value.(string)
		if !ok {
			text = fmt.Sprint(value)
		}
		out[variable] = text
	}
	return out
}

// Bindings that name a variable and a reference of the store, the references as they are read
func valid(spec Spec, bindings map[string]string) map[string]string {
	out := map[string]string{}
	for variable, reference := range bindings {
		if checkBinding(spec, variable, reference, reference) == nil {
			out[variable] = reference
		}
	}
	return out
}

// Why a variable can't be filled from the reference in the store, nil when it can: a name no variable can have, or a reference of another
// store. The reference is judged as it reads, each ${NAME} in it standing for the variable it names, and said as it is written
func checkBinding(spec Spec, variable, written, read string) error {
	if err := checkVariable(variable); err != nil {
		return err
	}
	if spec.Scheme != "" && !strings.HasPrefix(strings.TrimSpace(read), spec.Scheme+"://") {
		return fmt.Errorf("%q is not a reference of %s. A reference starts with %s://, such as %s.", written, spec.Label, spec.Scheme,
			spec.Example)
	}
	return nil
}

// Why no variable a store fills can have the name, nil when one can
func checkVariable(name string) error {
	if !config.EnvName(name) {
		return fmt.Errorf("%q can't be the name of a variable. A name has only letters, digits and underscores, and starts with a letter.", name)
	}
	return nil
}

// Store of the profile with the name that fills named variables, a refusal in a person's words for any other
func (h *Secrets) mapped(cfg *config.Config, name string) (Spec, error) {
	source, ok := h.Source(cfg, name)
	if !ok {
		return Spec{}, fmt.Errorf("icebath has no secret store named %s.", name)
	}
	if spec := source.Spec(); spec.Shape == Mapped {
		return spec, nil
	}
	return Spec{}, fmt.Errorf("%s fills every variable it holds, so none is set from it one by one.", source.Spec().Label)
}

// Fills the variable from the reference in the store, the reference checked as it reads before it is kept as it is written, then fetches
// the stores again; a reference the variable is filled from already, as it is written, leaves the settings as they are
func (h *Secrets) Bind(cfg *config.Config, name, variable, reference string) error {
	spec, err := h.mapped(cfg, name)
	if err != nil {
		return err
	}
	variable, reference = strings.TrimSpace(variable), strings.TrimSpace(reference)
	if held, bound := h.WrittenBindings(cfg, name)[variable]; bound && strings.TrimSpace(held) == reference {
		return nil
	}
	if err := checkBinding(spec, variable, reference, Expand(cfg, reference)); err != nil {
		return err
	}
	if err := cfg.Set(secretsconfig.Of(name, secretsconfig.Env)+"."+variable, reference); err != nil {
		return err
	}
	h.Reset(cfg)
	return nil
}

// Stops filling the variable from the store, then fetches the stores again; false when the store did not fill it
func (h *Secrets) Unbind(cfg *config.Config, name, variable string) (bool, error) {
	if _, err := h.mapped(cfg, name); err != nil {
		return false, err
	}
	variable = strings.TrimSpace(variable)
	if _, bound := h.WrittenBindings(cfg, name)[variable]; !bound {
		return false, nil
	}
	if err := cfg.Set(secretsconfig.Of(name, secretsconfig.Env)+"."+variable, nil); err != nil {
		return false, err
	}
	h.Reset(cfg)
	return true, nil
}

// Store that keeps something of how it stands between the times it is asked what it lacks, such as what its program said of a sign-in,
// which it forgets as the profile turns it on or off or removes its token
type Forgetter interface {
	Forget()
}

// Has the store forget what it keeps of how it stands, when it keeps anything
func forget(source Source) {
	if forgetter, ok := source.(Forgetter); ok {
		forgetter.Forget()
	}
}

// Turns the store on or off for the profile, then fetches the stores again so what it fills comes or goes at once
func (h *Secrets) Switch(cfg *config.Config, name string, on bool) error {
	source, ok := h.Source(cfg, name)
	if !ok {
		return fmt.Errorf("icebath has no secret store named %s. It has %s.", name, h.names(cfg))
	}
	if err := cfg.Set(secretsconfig.Of(name, secretsconfig.Enabled), on); err != nil {
		return err
	}
	forget(source)
	h.Reset(cfg)
	return nil
}

// Removes the token the store signs in with from the profile's keys file, then fetches the stores again; false when the keys file held none
func (h *Secrets) Forget(cfg *config.Config, name string) (bool, error) {
	source, ok := h.Source(cfg, name)
	if !ok {
		return false, fmt.Errorf("icebath has no secret store named %s. It has %s.", name, h.names(cfg))
	}
	spec := source.Spec()
	if spec.TokenSetting == "" && spec.TokenEnv == "" {
		return false, fmt.Errorf("%s signs in with no token.", spec.Label)
	}
	removed, err := cfg.RemoveEnv(h.TokenEnv(cfg, spec))
	if err != nil || !removed {
		return removed, err
	}
	forget(source)
	h.Reset(cfg)
	return true, nil
}

// Names of every store of the profile, for a sentence
func (h *Secrets) names(cfg *config.Config) string {
	var names []string
	for _, source := range h.all(cfg) {
		names = append(names, source.Spec().Name)
	}
	return strings.Join(names, ", ")
}

// Why the stores of the profile can't be asked in the order named, nil when they can: a name no store has, or one named twice
func (h *Secrets) checkOrder(cfg *config.Config, names []string) error {
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if _, ok := h.Source(cfg, name); !ok {
			return fmt.Errorf("icebath has no secret store named %s. It has %s.", name, h.names(cfg))
		}
		if seen[name] {
			return fmt.Errorf("%s is named twice in the order of the stores.", name)
		}
		seen[name] = true
	}
	return nil
}

// Asks the stores in the order named, those not named after them in the order they are registered, then fetches them again; the order as it
// is written already leaves the settings as they are
func (h *Secrets) Reorder(cfg *config.Config, names []string) error {
	if err := h.checkOrder(cfg, names); err != nil {
		return err
	}
	if config.Equal(cfg.Written(secretsconfig.Sources), names) {
		return nil
	}
	if err := cfg.Set(secretsconfig.Sources, names); err != nil {
		return err
	}
	h.Reset(cfg)
	return nil
}

// What a fetch of a store does with one variable: export, override, skip_set, skip_token or unresolved; exported or overrode once set
type Outcome struct{ Name, Action string }

// Fetches the store now, neither reading nor writing its cache, and says what the next start does with each variable it holds and why a
// bound one could not be read. Apply sets those it would set for the profile until the stores are fetched again
func (h *Secrets) Preview(ctx context.Context, cfg *config.Config, name string, apply bool) ([]Outcome, []string, error) {
	source, ok := h.Source(cfg, name)
	if !ok {
		return nil, nil, fmt.Errorf("icebath has no secret store named %s. It has %s.", name, h.names(cfg))
	}
	spec := source.Spec()
	// The variables the profile has without its stores are what the store reads and what its values are judged against alike
	plain := cfg.Plain()
	existing := h.unscoped(plain, gaps(plain))
	result := h.fetch(ctx, source, Fetch{Config: plain, Env: maps.Clone(existing), Fresh: true})
	if !result.OK() {
		return nil, result.Warnings, fmt.Errorf("%s", strs.Sentence(result.Error))
	}
	tokenEnv, override := h.TokenEnv(cfg, spec), h.Overrides(cfg, name)
	var outcomes []Outcome
	set := map[string]string{}
	for _, variable := range slices.Sorted(maps.Keys(result.Secrets)) {
		action := Action(variable, tokenEnv, existing, override)
		if apply && (action == "export" || action == "override") {
			set[variable] = result.Secrets[variable]
			action = map[string]string{"export": "exported", "override": "overrode"}[action]
		}
		outcomes = append(outcomes, Outcome{Name: variable, Action: action})
	}
	if spec.Shape == Mapped {
		for _, variable := range slices.Sorted(maps.Keys(valid(spec, h.Bindings(cfg, name)))) {
			if _, got := result.Secrets[variable]; !got {
				outcomes = append(outcomes, Outcome{Name: variable, Action: "unresolved"})
			}
		}
	}
	if apply {
		h.Export(cfg, name, set)
	}
	return outcomes, result.Warnings, nil
}

// One setting of a store that its own steps keep, such as the project Bitwarden loads, nil taking it out of the settings file
type Saved struct {
	Key   string
	Value any
}

// Keeps the settings a store's own steps give, such as those its setup chose: each checked as a person's write of it is checked and found
// unlocked before any is written, so a refusal leaves the settings as they were, then each written in order. A setting given as the profile
// has it already, as a person wrote it, is not written at all, so the settings file keeps it as it holds it, references, comments and all;
// nor is a nil one the file holds nothing of. The caller fetches the stores again
func Save(cfg *config.Config, settings ...Saved) error {
	var changed []Saved
	for _, each := range settings {
		if each.Value == nil && cfg.Stored(each.Key) == nil || each.Value != nil && config.Equal(cfg.Written(each.Key), each.Value) {
			continue
		}
		if locked := cfg.Lock(each.Key); locked != nil {
			return locked
		}
		if err := cfg.Refused(each.Key, each.Value); err != nil {
			return err
		}
		changed = append(changed, each)
	}
	for _, each := range changed {
		if err := cfg.Set(each.Key, each.Value); err != nil {
			return err
		}
	}
	return nil
}

// Takes every write a person asks for of the settings of the stores: the order they are asked in and whether one is on, each checked and
// made through the functions the page uses, the variables of a store that fills named ones checked against its references, and every other
// setting of theirs, after which the stores are fetched again so the change holds at once. A variable renamed keeps its place and its
// reference as written, checked under its new name, and nothing else of the stores takes a new name
func (h *Secrets) guard(cfg *config.Config) {
	cfg.Guard(secretsconfig.Key, config.Guard{Check: h.check, Write: h.write, Rename: h.rename})
}

// Parts of a key under the settings of the stores: the store and its setting, then what is under that, such as the name of a variable
func parts(key string) (store, setting, rest string) {
	under, _ := strings.CutPrefix(key, secretsconfig.Key+".")
	store, after, _ := strings.Cut(under, ".")
	setting, rest, _ = strings.Cut(after, ".")
	return store, setting, rest
}

// Why a variable named as it is written can't hold the credential of a store, nil when it can, the name judged as it reads
func checkTokenEnv(cfg *config.Config, value any) error {
	name, _ := value.(string)
	if value != nil && !config.EnvName(strings.TrimSpace(Expand(cfg, name))) {
		return fmt.Errorf("%q can't be the name of a variable. A name has only letters, digits and underscores, and starts with a letter.", name)
	}
	return nil
}

// Why the value can't be kept under the key, nil when it can. A table of the settings of every store or of one store is checked part by
// part, as each part would be written on its own; a new reference and a variable named for a credential are judged as they read, each
// ${NAME} standing for the variable it names, and said as they are written
func (h *Secrets) check(cfg *config.Config, key string, value any) error {
	if strings.EqualFold(key, secretsconfig.Sources) {
		var order []string
		switch names := value.(type) {
		case []string:
			order = names
		case []any:
			for _, name := range names {
				order = append(order, fmt.Sprint(name))
			}
		}
		return h.checkOrder(cfg, order)
	}
	store, setting, rest := parts(key)
	if table, whole := value.(map[string]any); whole && (strings.EqualFold(key, secretsconfig.Key) || setting == "") {
		for _, name := range slices.Sorted(maps.Keys(table)) {
			if err := h.check(cfg, key+"."+name, table[name]); err != nil {
				return err
			}
		}
		return nil
	}
	source, ok := h.Source(cfg, store)
	if !ok {
		return nil
	}
	spec := source.Spec()
	if spec.TokenSetting != "" && setting == spec.TokenSetting && rest == "" {
		return checkTokenEnv(cfg, value)
	}
	if setting != secretsconfig.Env {
		return nil
	}
	// A reference the settings hold already is no new one: a write that keeps it, under its own name or another as a rename gives it, is
	// judged by the name alone, so a variable this environment does not set holds back no other change of the table
	held := map[string]bool{}
	for _, reference := range h.WrittenBindings(cfg, store) {
		held[strings.TrimSpace(reference)] = true
	}
	judge := func(variable string, value any) error {
		text := strings.TrimSpace(fmt.Sprint(value))
		if held[text] {
			return checkVariable(variable)
		}
		return checkBinding(spec, variable, text, Expand(cfg, text))
	}
	if rest != "" {
		if value == nil {
			return nil
		}
		return judge(rest, value)
	}
	table, _ := value.(map[string]any)
	for _, variable := range slices.Sorted(maps.Keys(table)) {
		if table[variable] == nil {
			continue
		}
		if err := judge(variable, table[variable]); err != nil {
			return err
		}
	}
	return nil
}

// Gives a variable a store fills from its references the name to, in place, as a person asks for it, then fetches the stores again, so the
// store fills the variable under its new name alone from now on. The new name is checked as Bind checks the name of a variable; the
// reference moves as it is written, its place and its comments with it, and is judged by the write that changes it, so a variable whose
// reference reads as nothing now, such as one naming a variable this environment does not set, can be renamed and fixed in one save.
// Nothing else the stores keep takes a name of a person's: a store, a setting of one and a section of one are refused, as icebath names
// each, as is a variable of a store that fills none by name
func (h *Secrets) rename(cfg *config.Config, key, to string) (bool, error) {
	store, setting, rest := parts(key)
	if !strings.HasPrefix(key, secretsconfig.Key+".") || setting != secretsconfig.Env || rest == "" || strings.Contains(rest, ".") {
		return true, fmt.Errorf("%s can't be renamed. Of the settings of the secret stores, only the variables a store fills take a name "+
			"of yours.", key)
	}
	if _, err := h.mapped(cfg, store); err != nil {
		return true, err
	}
	if err := checkVariable(to); err != nil {
		return true, err
	}
	if err := cfg.Move(key, to); err != nil {
		return true, err
	}
	h.Reset(cfg)
	return true, nil
}

// Makes a write the check takes: a store turned on or off through Switch, any other setting kept as it is, then the stores fetched again
func (h *Secrets) write(cfg *config.Config, key string, value any) (bool, error) {
	if err := h.check(cfg, key, value); err != nil {
		return false, err
	}
	store, setting, rest := parts(key)
	if on, ok := value.(bool); ok && setting == secretsconfig.Enabled && rest == "" {
		if _, known := h.Source(cfg, store); known {
			return true, h.Switch(cfg, store, on)
		}
	}
	if err := cfg.Set(key, value); err != nil {
		return true, err
	}
	h.Reset(cfg)
	return true, nil
}
