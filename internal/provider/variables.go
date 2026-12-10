package provider

import (
	"slices"
	"strings"
)

// Variable describes an environment variable declared by an API-key provider kind.
type Variable struct {
	Name string
	// Kind is the first spec declaring this variable, and Label is its display name.
	Kind, Label string
	// About describes the variable, Prompt is the setup prompt text, and SignupURL is the provider key portal.
	About, Prompt, SignupURL string
	// Secret is true for API keys and false for base URL overrides.
	Secret bool
}

// Variables returns unique environment variables declared across API-key specs in registration order without reading config.
func (r *Registry) Variables() []Variable {
	var variables []Variable
	seen := map[string]bool{}
	for _, spec := range r.Specs() {
		if spec.Auth != AuthAPIKey {
			continue
		}
		for _, name := range append(slices.Clone(spec.KeyEnv), spec.BaseURLEnv) {
			if name = strings.TrimSpace(name); name == "" || seen[name] {
				continue
			}
			seen[name] = true
			variables = append(variables, declared(spec, name))
		}
	}
	return variables
}

// Declared returns the Variable matching name, or false if unregistered.
func (r *Registry) Declared(name string) (Variable, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Variable{}, false
	}
	for _, variable := range r.Variables() {
		if variable.Name == name {
			return variable, true
		}
	}
	return Variable{}, false
}

// declared builds a Variable descriptor for name under spec.
func declared(spec Spec, name string) Variable {
	label := spec.Label()
	variable := Variable{Name: name, Kind: spec.Name, Label: label, SignupURL: spec.SignupURL, Secret: !strings.HasSuffix(name, "_URL")}
	if variable.Secret {
		variable.About, variable.Prompt = label+" API key", label+" API key"
	} else {
		variable.About, variable.Prompt = label+" base URL override", label+" base URL, or empty for default"
	}
	return variable
}
