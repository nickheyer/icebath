package cli

import (
	"os"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// Registrant registers CLI sign-in flows for provider kinds.
type Registrant interface {
	SignIns() []credentials.SignIn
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

// SignIns stores registered CLI sign-in flows for auth add.
type SignIns struct {
	Registry
	// Looks up an environment variable for a profile during terminal sign-in.
	getenv func(profile, name string) string
}

func New() *SignIns {
	return &SignIns{}
}

// Env configures profile-scoped environment lookup for terminal sign-ins.
func (s *SignIns) Env(getenv func(profile, name string) string) {
	s.getenv = getenv
}

// Getenv looks up an environment variable in the profile environment, falling back to os.Getenv.
func (s *SignIns) Getenv(profile, name string) string {
	if s.getenv == nil {
		return os.Getenv(name)
	}
	return s.getenv(profile, name)
}
