package speech

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// Key returns a service credential from the profile environment variable or a connected provider account.
func (j *Job) Key(variable string, kinds ...string) string {
	return j.KeyAuth(variable, "", kinds...)
}

// KeyAuth behaves like Key, restricting account credentials to auth when non-empty.
func (j *Job) KeyAuth(variable string, auth provider.AuthKind, kinds ...string) string {
	if key := j.Getenv(variable); key != "" {
		return key
	}
	for _, kind := range kinds {
		if credential, ok := j.credentialAuth(kind, auth); ok {
			return strings.TrimSpace(credential.APIKey)
		}
	}
	return ""
}

// glanced caches a read-only credential lookup during a status survey.
type glanced struct {
	credential credentials.Credential
	ok         bool
}

// credential returns a connected provider credential, caching read-only lookups in surveys
// and refreshing expired sign-ins on live execution jobs.
func (j *Job) credential(kind string) (credentials.Credential, bool) {
	return j.credentialAuth(kind, "")
}

func (j *Job) credentialAuth(kind string, auth provider.AuthKind) (credentials.Credential, bool) {
	if j.Speech == nil || j.Speech.providers == nil || j.Speech.credentials == nil {
		return credentials.Credential{}, false
	}
	if j.survey != nil {
		key := kind + ":" + string(auth)
		found := j.survey.credentials.get(key, func() glanced {
			credential, ok := web.ViewCredentialAuth(j.Speech.providers, j.Speech.credentials, j.Config, kind, auth)
			return glanced{credential: credential, ok: ok}
		})
		return found.credential, found.ok
	}
	return web.CredentialAuth(j.context(), j.Speech.providers, j.Speech.credentials, j.Config, kind, auth)
}

// context returns the job request context, or context.Background() if unset.
func (j *Job) context() context.Context {
	if j.ctx != nil {
		return j.ctx
	}
	return context.Background()
}

// For binds ctx to the job so credential refreshes respect request cancellation.
func (j *Job) For(ctx context.Context) *Job {
	j.ctx = ctx
	return j
}

// Provider returns the configured provider instance ID for kind, caching lookups in survey jobs.
func (j *Job) Provider(kind string) string {
	look := func() string {
		for _, instance := range j.Speech.providers.Instances(j.Config) {
			if instance.Known && instance.Spec.Name == kind {
				return instance.ID
			}
		}
		return ""
	}
	if j.survey != nil {
		return j.survey.providers.get(kind, look)
	}
	return look()
}

// Accounts is what a speech plugin needs to resolve its own provider's sign-in credentials.
type Accounts struct {
	Providers   *provider.Registry
	Credentials *credentials.Registry
	// Reading is true for a status survey, which looks credentials up without refreshing an expired sign-in.
	Reading bool
}

// Accounts returns the job's provider and credential registries and the context a credential refresh runs under.
func (j *Job) Accounts() (context.Context, Accounts) {
	return j.context(), Accounts{Providers: j.Speech.providers, Credentials: j.Speech.credentials, Reading: j.survey != nil}
}
