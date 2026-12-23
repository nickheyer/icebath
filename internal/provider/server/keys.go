package server

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// keyWays returns the ways a provider kind that takes keys is connected by besides its own sign-ins: an API key the user pastes, and
// an environment variable of the profile that holds the key. Both run on the server as any sign-in does, so a client connects a key
// without knowing the names of the account fields that hold it.
func keyWays(spec provider.Spec) []credentials.SignIn {
	if spec.Hidden || !spec.Keyed() {
		return nil
	}
	return []credentials.SignIn{
		{Spec: spec.Name, Title: "API key", About: "Paste a key from your " + spec.Label() + " account", Type: credentials.APIKey,
			Name: credentials.APIKey, Run: askKey(spec), Attended: true},
		{Spec: spec.Name, Title: "Environment variable", About: "Read the key from an environment variable", Type: credentials.KeyEnv,
			Name: credentials.KeyEnv, Run: askVariable(spec), Attended: true},
	}
}

// askKey returns the flow that asks for an API key of spec and hands it back as the account's key.
func askKey(spec provider.Spec) func(p *credentials.Prompter) (credentials.Signed, error) {
	return func(p *credentials.Prompter) (credentials.Signed, error) {
		if spec.SignupURL != "" {
			p.Say("Get a key at %s.", spec.SignupURL)
		}
		typed, ok := p.Ask("API key", true)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		key := strings.TrimSpace(typed)
		if key == "" {
			return credentials.Signed{}, credentials.Failed(spec.Name, "no_key", "No API key was entered, so no account was added.", false, nil)
		}
		return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: key}}, nil
	}
}

// askVariable returns the flow that asks for the environment variable holding an API key of spec, offering the kind's own variable
// when the answer is empty, and hands its name back for the account to read the key from.
func askVariable(spec provider.Spec) func(p *credentials.Prompter) (credentials.Signed, error) {
	return func(p *credentials.Prompter) (credentials.Signed, error) {
		label, fallback := "Environment variable", ""
		if names := spec.KeyEnvNames(); len(names) > 0 {
			fallback = names[0]
			label = "Environment variable (leave empty for " + fallback + ")"
		}
		typed, ok := p.Ask(label, false)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		name := strings.TrimSpace(typed)
		if name == "" {
			name = fallback
		}
		switch {
		case name == "":
			return credentials.Signed{}, credentials.Failed(spec.Name, "no_variable", "No environment variable was entered, so no account "+
				"was added.", false, nil)
		case !config.EnvName(name):
			return credentials.Signed{}, credentials.Failed(spec.Name, "bad_variable", name+" is not a variable name. Use letters, digits "+
				"and underscores.", false, nil)
		}
		return credentials.Signed{Fields: map[string]any{providerconfig.KeyEnv: name}}, nil
	}
}

// browserElsewhere reports whether the user's browser is on another computer than the server: the request says so, or, unless the
// client says it shares the server's computer, the request came from another computer, or an in-process client runs in a remote
// session with no browser of its own.
func browserElsewhere(ctx context.Context, request *providerv1.StartSignInRequest) bool {
	switch {
	case request.GetRemote():
		return true
	case request.GetHere():
		return false
	}
	return server.Elsewhere(ctx) || server.Own(ctx) && credentials.Remote()
}
