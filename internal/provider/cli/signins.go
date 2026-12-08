package cli

import (
	"os"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// Ways a plugin adds to sign the accounts of its kinds in from the command line
type Registrant interface {
	SignIns() []credentials.SignIn
}

// Registrant that keeps a profile's choice of provider in a setting, such as the agent's provider of new sessions: the key of the setting,
// which a logout clears when it names the provider logged out of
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

// Keys of the settings the registrants keep a profile's choice of provider in, in the order they registered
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
	// Variable of the environment a profile has on this computer, which a sign-in typed in this terminal reads for the profile it is of
	getenv func(profile, name string) string
}

func New() *SignIns {
	return &SignIns{}
}

// Has a sign-in typed in this terminal read the environment this computer keeps of the profile it is of, its .env and secret stores among
// it, rather than this process's alone
func (s *SignIns) Env(getenv func(profile, name string) string) {
	s.getenv = getenv
}

// Variable of the environment of the profile a sign-in typed in this terminal is of, this process's when nothing set where to read it
func (s *SignIns) Getenv(profile, name string) string {
	if s.getenv == nil {
		return os.Getenv(name)
	}
	return s.getenv(profile, name)
}
