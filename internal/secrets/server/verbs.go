package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs is what SecretService and /secrets do with the secret stores of a profile: list them, load them again, turn them on and off,
// map, rename and unmap the variables of a mapped store, set the order they are asked in, forget a token and preview a load. Each verb
// answers with the sentence a person reads, and refuses with a Connect error that says what to do.
type Verbs struct {
	config  *config.Config
	secrets *secrets.Secrets
}

// Profile returns the configuration of the profile a request names, or of the caller's profile when the name is empty, and refuses a
// profile the connection does not reach or a plugin runs elsewhere.
func (v *Verbs) Profile(ctx context.Context, name string) (*config.Config, error) {
	return server.ProfileHere(ctx, v.config, name)
}

// refuse wraps a validation or precondition error for RPC callers.
func refuse(err error) error {
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// Sources lists the stores of cfg's profile in the order they are asked. bare lists names, labels, shapes and sections alone, without
// asking any store or running any program.
func (v *Verbs) Sources(ctx context.Context, cfg *config.Config, bare bool) *secretsv1.SourcesResponse {
	if bare {
		response := &secretsv1.SourcesResponse{}
		for _, source := range v.secrets.Asked(cfg) {
			spec := source.Spec()
			response.Sources = append(response.Sources, &secretsv1.Source{Name: spec.Name, Label: spec.Label, Shape: spec.Shape,
				Section: secretsconfig.Section(spec.Name)})
		}
		return response
	}
	return v.sources(ctx, cfg, false, func() secrets.Report { return v.secrets.Report(cfg) })
}

// Reload loads every store of cfg's profile again and lists the stores.
func (v *Verbs) Reload(ctx context.Context, cfg *config.Config) *secretsv1.SourcesResponse {
	return v.sources(ctx, cfg, true, func() secrets.Report { return v.secrets.Reset(cfg) })
}

// sources evaluates store states alongside running pass (Report or Reset) and returns a SourcesResponse.
func (v *Verbs) sources(ctx context.Context, cfg *config.Config, fresh bool, pass func() secrets.Report) *secretsv1.SourcesResponse {
	asked, states, report := v.secrets.States(ctx, cfg, fresh, pass)
	done := map[string]secrets.SourceReport{}
	for _, source := range report.Sources {
		done[source.Name] = source
	}
	response := &secretsv1.SourcesResponse{Conflicts: report.Conflicts}
	for i, source := range asked {
		spec := source.Spec()
		state := states[i]
		message := &secretsv1.Source{Name: spec.Name, Label: spec.Label, Shape: spec.Shape, Enabled: state.On, Needs: state.Needs, Lacks: state.Lacks,
			Fills: int32(state.Fills), Section: secretsconfig.Section(spec.Name), Scheme: spec.Scheme, Example: spec.Example, Find: spec.Find, TokenEnv: state.TokenEnv,
			TokenSet: state.TokenSet}
		for _, fact := range state.Facts {
			message.Facts = append(message.Facts, &secretsv1.Fact{Label: fact.Label, Value: fact.Value})
		}
		// Return unexpanded references so edits preserve ${NAME} syntax.
		if spec.Shape == secrets.Mapped {
			bindings := v.secrets.WrittenBindings(cfg, spec.Name)
			for _, variable := range slices.Sorted(maps.Keys(bindings)) {
				message.Bindings = append(message.Bindings, &secretsv1.Binding{Variable: variable, Reference: strings.TrimSpace(bindings[variable])})
			}
		}
		if got, ok := done[spec.Name]; ok {
			message.Applied, message.Existing, message.Claimed, message.Protected, message.Invalid = got.Applied, got.Existing, got.Claimed, got.Protected, got.Invalid
			message.Error, message.Kind, message.Warnings = got.Result.Error, string(got.Result.Kind), got.Result.Warnings
			message.Remedy = v.secrets.Remedy(cfg, spec, got.Result.Kind)
		}
		response.Sources = append(response.Sources, message)
	}
	return response
}

// Label returns the name for people of the store named name in cfg's profile, or name when no store has it.
func (v *Verbs) Label(cfg *config.Config, name string) string {
	if source, ok := v.secrets.Source(cfg, name); ok {
		return source.Spec().Label
	}
	return name
}

// Has reports whether cfg's profile has a store named name.
func (v *Verbs) Has(cfg *config.Config, name string) bool {
	_, ok := v.secrets.Source(cfg, name)
	return ok
}

// Shape returns how the store named name loads, mapped or bulk, or empty when cfg's profile has no such store.
func (v *Verbs) Shape(cfg *config.Config, name string) string {
	if source, ok := v.secrets.Source(cfg, name); ok {
		return source.Spec().Shape
	}
	return ""
}

// Variables returns the variables the store named name maps in cfg's profile, by name.
func (v *Verbs) Variables(cfg *config.Config, name string) []string {
	return slices.Sorted(maps.Keys(v.secrets.WrittenBindings(cfg, name)))
}

// Named returns the name of the store of cfg's profile that typed names by its name or its label, in any letter case, or typed itself
// when no store has it, so the verb refuses it with the stores there are.
func (v *Verbs) Named(cfg *config.Config, typed string) string {
	typed = strings.TrimSpace(typed)
	for _, source := range v.secrets.Ordered(cfg) {
		if spec := source.Spec(); strings.EqualFold(spec.Name, typed) || strings.EqualFold(spec.Label, typed) {
			return spec.Name
		}
	}
	return typed
}

// Switch turns the store named name on or off for cfg's profile, loads the stores again and says what the store does now.
func (v *Verbs) Switch(ctx context.Context, cfg *config.Config, name string, on bool) (string, error) {
	if err := v.secrets.Switch(cfg, name, on); err != nil {
		return "", refuse(err)
	}
	label := v.Label(cfg, name)
	if !on {
		return label + " is off. Its settings and its token are kept.", nil
	}
	source, ok := v.secrets.Source(cfg, name)
	if !ok {
		return label + " is on.", nil
	}
	switch state := v.secrets.State(ctx, cfg, source); {
	case state.Lacks != "":
		return label + " is on, but it loads nothing yet. " + strs.Full(state.Lacks), nil
	case state.Fills > 0:
		return label + " is on and fills " + strs.Count(state.Fills, "variable") + ".", nil
	}
	return label + " is on.", nil
}

// Bind maps variable to reference in the mapped store named name and loads the stores again. add refuses a variable the store maps
// already, so adding a variable never replaces a mapping.
func (v *Verbs) Bind(cfg *config.Config, name, variable, reference string, add bool) (string, error) {
	bind := v.secrets.Bind
	if add {
		bind = v.secrets.Add
	}
	if err := bind(cfg, name, variable, reference); err != nil {
		return "", refuse(err)
	}
	variable = strings.TrimSpace(variable)
	if !v.secrets.Enabled(cfg, name) {
		return v.Label(cfg, name) + " will fill " + variable + " once it is on. Turn it on with /secrets on " + name + ".", nil
	}
	return v.Label(cfg, name) + " fills " + variable + " now.", nil
}

// Unbind removes the mapping of variable from the mapped store named name and loads the stores again. It refuses a variable the store
// does not map with CodeNotFound.
func (v *Verbs) Unbind(cfg *config.Config, name, variable string) (string, error) {
	removed, err := v.secrets.Unbind(cfg, name, variable)
	if err != nil {
		return "", refuse(err)
	}
	variable = strings.TrimSpace(variable)
	if !removed {
		return "", connect.NewError(connect.CodeNotFound, v.Label(cfg, name)+" does not map "+variable+".")
	}
	return v.Label(cfg, name) + " no longer fills " + variable + ". The item in " + v.Label(cfg, name) + " stays.", nil
}

// Rename renames variable to to in the mapped store named name, keeping its reference as written, and loads the stores again.
func (v *Verbs) Rename(cfg *config.Config, name, variable, to string) (string, error) {
	if err := v.secrets.Rename(cfg, name, variable, to); err != nil {
		return "", refuse(err)
	}
	return v.Label(cfg, name) + " fills " + strings.TrimSpace(to) + " instead of " + strings.TrimSpace(variable) + ".", nil
}

// Reorder puts the stores named first, in that order, loads the stores again and says the order they are asked in now.
func (v *Verbs) Reorder(cfg *config.Config, names []string) (string, error) {
	if err := v.secrets.Reorder(cfg, names); err != nil {
		return "", refuse(err)
	}
	return "Stores are asked in this order: " + v.Order(cfg) + ".", nil
}

// Order says the stores of cfg's profile in the order they are asked: mapped stores, then bulk stores.
func (v *Verbs) Order(cfg *config.Config) string {
	var labels []string
	for _, source := range v.secrets.Asked(cfg) {
		labels = append(labels, source.Spec().Label)
	}
	return strs.And(labels)
}

// Forget removes the token of the store named name from the keys file of cfg's profile and loads the stores again. It refuses with
// CodeNotFound when the keys file holds no token for it.
func (v *Verbs) Forget(cfg *config.Config, name string) (string, error) {
	removed, err := v.secrets.Forget(cfg, name)
	if err != nil {
		return "", refuse(err)
	}
	label := v.Label(cfg, name)
	if !removed {
		return "", connect.NewError(connect.CodeNotFound, "Your keys file holds no token for "+label+".")
	}
	return "Removed the " + label + " token from your keys file. " + label + " cannot sign in until it is set up again from your icebath " +
		"client.", nil
}

// Preview loads the store named name without its cache and says what the load does with each variable, and sets the variables it
// exports or overrides now when apply is set.
func (v *Verbs) Preview(ctx context.Context, cfg *config.Config, name string, apply bool) (*secretsv1.PreviewResponse, error) {
	outcomes, warnings, err := v.secrets.Preview(ctx, cfg, name, apply)
	if err != nil {
		return nil, refuse(err)
	}
	response := &secretsv1.PreviewResponse{Warnings: warnings}
	for _, outcome := range outcomes {
		action, said := secrets.ActionOf(outcome.Action)
		response.Outcomes = append(response.Outcomes, &secretsv1.Outcome{Name: outcome.Name, Action: action, Said: said})
	}
	return response, nil
}
