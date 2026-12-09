package provider

import (
	"slices"
	"strings"
)

// Variable is an environment variable a provider kind that signs in with a key declares: its key or its base URL
type Variable struct {
	Name string
	// Kind that declares it first, by its spec name, and the label it is shown with
	Kind, Label string
	// About says what it holds, Prompt is the question a setup step asks for it, and SignupURL is where a key is made
	About, Prompt, SignupURL string
	// Secret reports a key, false for a base URL
	Secret bool
}

// Variables returns the variables every kind signing in with a key declares, its KeyEnv then its BaseURLEnv, each once: the first kind
// in Specs order that declares a name keeps it, so a fixed kind comes before a live one, and a kind registered later only adds names. It
// reads no settings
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

// Declared reports the variable the kinds declare under the name, false for none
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

// Variable the kind declares under the name: a key, unless the name ends in _URL, as a base URL's does
func declared(spec Spec, name string) Variable {
	label := spec.Label()
	variable := Variable{Name: name, Kind: spec.Name, Label: label, SignupURL: spec.SignupURL, Secret: !strings.HasSuffix(name, "_URL")}
	if variable.Secret {
		variable.About, variable.Prompt = label+" API key", label+" API key"
	} else {
		variable.About, variable.Prompt = label+" base URL override", label+" base URL, empty for the default"
	}
	return variable
}
