package secrets

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// State describes a store's status and configuration for a profile.
type State struct {
	On bool
	// Needs is a short status label and Lacks is a full explanation when the store cannot load secrets.
	Needs, Lacks string
	// Fills is the count of mapped bindings or secrets applied in the last bulk fetch.
	Fills int
	// TokenEnv is the unexpanded credential variable name, and TokenSet reports whether it is non-empty.
	TokenEnv string
	TokenSet bool
	// Facts is what a Describer store says about itself
	Facts []Fact
}

// Needer is implemented by stores that report missing prerequisites such as binaries or sign-in state.
type Needer interface {
	// Needs returns a short label and a full sentence describing missing prerequisites, or empty strings if ready.
	Needs(ctx context.Context, fetch Fetch) (short, sentence string)
}

// State returns the store's current status, prerequisite state, binding count, and credential status.
func (h *Secrets) State(ctx context.Context, cfg *config.Config, source Source) State {
	plain := cfg.Plain()
	state := h.standing(ctx, cfg, plain, h.unscoped(plain, gaps(plain)), source, false)
	if !state.On {
		return state
	}
	return settled(source.Spec(), state, h.Report(cfg))
}

// States concurrently checks store prerequisites alongside running pass (such as Report or Reset) and returns combined store states.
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

// standing evaluates a store's configuration and prerequisites before applying the last fetch report.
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
	if describer, ok := source.(Describer); ok {
		state.Facts = describer.Describe(ctx, Fetch{Config: plain, Env: maps.Clone(env), Fresh: fresh})
	}
	if spec.Shape == Mapped {
		state.Fills = len(valid(spec, h.Bindings(cfg, spec.Name)))
	}
	return state
}

// settled updates an enabled store's state with bulk fill counts and fetch errors from report.
func settled(spec Spec, state State, report Report) State {
	for _, done := range report.Sources {
		if done.Name != spec.Name {
			continue
		}
		if spec.Shape == Bulk {
			state.Fills = len(done.Applied)
		}
		if done.Result.Error != "" && state.Needs == "" {
			state.Needs, state.Lacks = "Failed", "Last fetch failed. "+strs.Sentence(done.Result.Error)
		}
	}
	return state
}

// Bindings returns expanded variable-to-reference mappings for a mapped store.
func (h *Secrets) Bindings(cfg *config.Config, name string) map[string]string {
	out := boundTo(cfg.Get(secretsconfig.Of(name, secretsconfig.Env)))
	for variable, reference := range out {
		out[variable] = strings.TrimSpace(reference)
	}
	return out
}

// WrittenBindings returns unexpanded variable-to-reference mappings as written in config.
func (h *Secrets) WrittenBindings(cfg *config.Config, name string) map[string]string {
	return boundTo(cfg.Written(secretsconfig.Of(name, secretsconfig.Env)))
}

// boundTo converts a raw config table into a map of variable names to reference strings.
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

// valid filters bindings to those with valid variable names and store URI prefixes.
func valid(spec Spec, bindings map[string]string) map[string]string {
	out := map[string]string{}
	for variable, reference := range bindings {
		if checkBinding(spec, variable, reference, reference) == nil {
			out[variable] = reference
		}
	}
	return out
}

// checkBinding validates a variable name and its expanded reference, reporting errors with the written reference text.
func checkBinding(spec Spec, variable, written, read string) error {
	if err := checkVariable(variable); err != nil {
		return err
	}
	if spec.Scheme != "" && !strings.HasPrefix(strings.TrimSpace(read), spec.Scheme+"://") {
		return fmt.Errorf("%q is not a valid %s reference. References must start with %s://, such as %s.", written, spec.Label, spec.Scheme,
			spec.Example)
	}
	return nil
}

// checkVariable validates that name is a valid environment variable identifier.
func checkVariable(name string) error {
	if !config.EnvName(name) {
		return fmt.Errorf("%q is not a valid variable name. Names must start with a letter and contain only letters, digits, and underscores.", name)
	}
	return nil
}

// mapped returns the Spec for a mapped store, or a user-facing error if unknown or bulk.
func (h *Secrets) mapped(cfg *config.Config, name string) (Spec, error) {
	source, ok := h.Source(cfg, name)
	if !ok {
		return Spec{}, fmt.Errorf("icebath has no secret store named %s.", name)
	}
	if spec := source.Spec(); spec.Shape == Mapped {
		return spec, nil
	}
	return Spec{}, fmt.Errorf("%s loads all secrets at once, so individual variables cannot be mapped to it.", source.Spec().Label)
}

// Bind maps variable to reference for a mapped store, validating the expanded reference while saving the written text, then resets the cache.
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

// Add maps a variable the store does not map yet, as Bind does, and refuses one it maps, so adding a variable never replaces a mapping.
func (h *Secrets) Add(cfg *config.Config, name, variable, reference string) error {
	spec, err := h.mapped(cfg, name)
	if err != nil {
		return err
	}
	if variable = strings.TrimSpace(variable); variable != "" {
		if _, bound := h.WrittenBindings(cfg, name)[variable]; bound {
			return fmt.Errorf("%s already maps %s. Change its reference instead of adding it again.", spec.Label, variable)
		}
	}
	return h.Bind(cfg, name, variable, reference)
}

// Rename renames a variable a mapped store fills to to, keeping its reference as written, and resets the cache. It refuses a variable
// the store does not map and a name it maps already.
func (h *Secrets) Rename(cfg *config.Config, name, variable, to string) error {
	spec, err := h.mapped(cfg, name)
	if err != nil {
		return err
	}
	variable, to = strings.TrimSpace(variable), strings.TrimSpace(to)
	bindings := h.WrittenBindings(cfg, name)
	if _, bound := bindings[variable]; !bound {
		return fmt.Errorf("%s does not map %s.", spec.Label, variable)
	}
	if err := checkVariable(to); err != nil {
		return err
	}
	if to == variable {
		return nil
	}
	if _, taken := bindings[to]; taken {
		return fmt.Errorf("%s already maps %s.", spec.Label, to)
	}
	return cfg.Rename(secretsconfig.Of(name, secretsconfig.Env)+"."+variable, to)
}

// Unbind removes a variable mapping from a mapped store and resets the cache.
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

// Forgetter is implemented by stores that cache prerequisite checks between State calls.
type Forgetter interface {
	Forget()
}

// forget clears cached prerequisite state on source if it implements Forgetter.
func forget(source Source) {
	if forgetter, ok := source.(Forgetter); ok {
		forgetter.Forget()
	}
}

// Switch enables or disables a store for the profile and resets the cache.
func (h *Secrets) Switch(cfg *config.Config, name string, on bool) error {
	source, ok := h.Source(cfg, name)
	if !ok {
		return fmt.Errorf("icebath has no secret store named %s. Available stores: %s.", name, h.names(cfg))
	}
	if err := cfg.Set(secretsconfig.Of(name, secretsconfig.Enabled), on); err != nil {
		return err
	}
	forget(source)
	h.Reset(cfg)
	return nil
}

// Forget removes the store's token from the profile keys file and resets the cache.
func (h *Secrets) Forget(cfg *config.Config, name string) (bool, error) {
	source, ok := h.Source(cfg, name)
	if !ok {
		return false, fmt.Errorf("icebath has no secret store named %s. Available stores: %s.", name, h.names(cfg))
	}
	spec := source.Spec()
	if spec.TokenSetting == "" && spec.TokenEnv == "" {
		return false, fmt.Errorf("%s does not use a token.", spec.Label)
	}
	removed, err := cfg.RemoveEnv(h.TokenEnv(cfg, spec))
	if err != nil || !removed {
		return removed, err
	}
	forget(source)
	h.Reset(cfg)
	return true, nil
}

// names returns a comma-separated list of all store names for error messages.
func (h *Secrets) names(cfg *config.Config) string {
	var names []string
	for _, source := range h.all(cfg) {
		names = append(names, source.Spec().Name)
	}
	return strings.Join(names, ", ")
}

// checkOrder validates that names contains only known, non-duplicate store names.
func (h *Secrets) checkOrder(cfg *config.Config, names []string) error {
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if _, ok := h.Source(cfg, name); !ok {
			return fmt.Errorf("icebath has no secret store named %s. Available stores: %s.", name, h.names(cfg))
		}
		if seen[name] {
			return fmt.Errorf("%s appears more than once in the store order.", name)
		}
		seen[name] = true
	}
	return nil
}

// Reorder updates secrets.sources priority order if changed and resets the cache.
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

// Outcome describes the action a store fetch takes for one variable.
type Outcome struct{ Name, Action string }

// Preview performs an uncached store fetch and reports what each variable would do, optionally applying the results.
func (h *Secrets) Preview(ctx context.Context, cfg *config.Config, name string, apply bool) ([]Outcome, []string, error) {
	source, ok := h.Source(cfg, name)
	if !ok {
		return nil, nil, fmt.Errorf("icebath has no secret store named %s. Available stores: %s.", name, h.names(cfg))
	}
	spec := source.Spec()
	// Evaluate store variables against the profile's unscoped environment.
	plain := cfg.Plain()
	existing := h.unscoped(plain, gaps(plain))
	result := h.fetch(ctx, source, Fetch{Config: plain, Env: maps.Clone(existing), Fresh: true})
	if !result.OK() {
		return nil, result.Warnings, fmt.Errorf("%s", strs.Sentence(result.Error))
	}
	judge := h.Judge(plain, spec, existing)
	var outcomes []Outcome
	set := map[string]string{}
	for _, variable := range slices.Sorted(maps.Keys(result.Secrets)) {
		action := judge(variable)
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

// Saved represents a single config key-value update; nil removes the key.
type Saved struct {
	Key   string
	Value any
}

// Save validates and writes changed store settings while skipping unchanged keys to preserve formatting and comments.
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

// guard registers config validation, write, and rename handlers for secrets settings.
func (h *Secrets) guard(cfg *config.Config) {
	cfg.Guard(secretsconfig.Key, config.Guard{Check: h.check, Write: h.write, Rename: h.rename})
}

// parts splits a secrets config key into store, setting, and remaining subkey.
func parts(key string) (store, setting, rest string) {
	under, _ := strings.CutPrefix(key, secretsconfig.Key+".")
	store, after, _ := strings.Cut(under, ".")
	setting, rest, _ = strings.Cut(after, ".")
	return store, setting, rest
}

// checkTokenEnv validates that an expanded token_env setting is a valid variable name.
func checkTokenEnv(cfg *config.Config, value any) error {
	name, _ := value.(string)
	if value != nil && !config.EnvName(strings.TrimSpace(Expand(cfg, name))) {
		return fmt.Errorf("%q is not a valid variable name. Names must start with a letter and contain only letters, digits, and underscores.", name)
	}
	return nil
}

// check validates writes under the secrets config section, evaluating new references and token_env values as expanded.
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
	// Allow existing written references to keep their value when moved or renamed even if an env var is currently unset.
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

// rename renames a mapped store variable in place while preserving comments and ordering.
func (h *Secrets) rename(cfg *config.Config, key, to string) (bool, error) {
	store, setting, rest := parts(key)
	if !strings.HasPrefix(key, secretsconfig.Key+".") || setting != secretsconfig.Env || rest == "" || strings.Contains(rest, ".") {
		return true, fmt.Errorf("%s cannot be renamed. Only store variables can be renamed in secret store settings.", key)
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

// write validates and applies a secrets config write, routing enabled toggles through Switch.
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
