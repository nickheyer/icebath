package cli

import (
	"os"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// Plugin facet that adds ways to sign in accounts at its kinds from the command line
type Registrant interface {
	SignIns() []credentials.SignIn
}

// Registrant that keeps a profile's choice of provider in a setting, such as the provider the agent starts new sessions with. Choice
// returns the setting's key, and a logout clears that setting when its value is the provider being signed out
type Chooser interface {
	Choice() string
}

type Registry struct {
	registrants registry.List[Registrant]
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

func (r *Registry) SignIns() []credentials.SignIn {
	var ways []credentials.SignIn
	for _, registrant := range r.registrants.All() {
		ways = append(ways, registrant.SignIns()...)
	}
	return ways
}

// Lists the keys for the settings where registrants keep a profile's choice of provider, in the order the registrants registered
func (r *Registry) Choices() []string {
	var keys []string
	for _, registrant := range r.registrants.All() {
		if chooser, ok := registrant.(Chooser); ok {
			keys = append(keys, chooser.Choice())
		}
	}
	return keys
}

// Sign-ins plugins register, run by auth add
type SignIns struct {
	Registry
	// Looks up a variable in the environment this computer keeps for a profile, for a sign-in typed in this terminal
	getenv func(profile, name string) string
}

func New() *SignIns {
	return &SignIns{}
}

// Sets where a sign-in typed in this terminal reads a profile's environment on this computer: its variables, its .env and its secret
// stores, rather than only this process's variables
func (s *SignIns) Env(getenv func(profile, name string) string) {
	s.getenv = getenv
}

// Looks up a variable for a sign-in typed in this terminal: in the profile's environment, or in the process environment until Env is set
func (s *SignIns) Getenv(profile, name string) string {
	if s.getenv == nil {
		return os.Getenv(name)
	}
	return s.getenv(profile, name)
}
