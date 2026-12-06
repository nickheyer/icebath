package speech

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// Key of a service: the variable of the profile's environment, otherwise the account of a provider of a kind the profile connected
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

// Credential of a kind a reading glanced at, and whether there is one
type glanced struct {
	credential credentials.Credential
	ok         bool
}

// Credential of a provider of a kind the profile connected. A reading, which only tells how the services stand, reads it once for every
// check that asks, as it is kept, nothing renewed or probed while its page waits. Any other job takes it as a call about to use it does,
// its sign-in renewed when due under the context of the request the job is for
func (j *Job) credential(kind string) (credentials.Credential, bool) {
	return j.credentialAuth(kind, "")
}

func (j *Job) credentialAuth(kind string, auth provider.AuthKind) (credentials.Credential, bool) {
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

// Context of the request the job is for, the background for a job of no request
func (j *Job) context() context.Context {
	if j.ctx != nil {
		return j.ctx
	}
	return context.Background()
}

// The job, for the request of the context given: its calls renew a sign-in under that context
func (j *Job) For(ctx context.Context) *Job {
	j.ctx = ctx
	return j
}

// Provider of the profile of a kind, by its name in the profile. Empty while the profile has none. A reading looks each kind up once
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

// Variable OpenAI's audio services prefer over the general OpenAI key, kept apart from routers that take OPENAI_API_KEY
const OpenAIAudioKey = "VOICE_TOOLS_OPENAI_KEY"

// Key of OpenAI's speech and transcription: the voice key, then the OpenAI key or account
func (j *Job) OpenAIKey() string {
	if key := j.Getenv(OpenAIAudioKey); key != "" {
		return key
	}
	return j.KeyAuth("OPENAI_API_KEY", provider.AuthAPIKey, "openai")
}

// Bearer of direct calls to xAI and where they go: the API key first when preferred, otherwise the Grok sign in first. A reading glances at
// each kind's credential as credential does. Any other job renews the sign-in when due
func (j *Job) XAI(preferKey bool) (web.XAI, bool) {
	if j.survey != nil {
		return web.ViewXAIBearer(j.Speech.providers, j.Speech.credentials, j.Config, preferKey)
	}
	return web.XAIBearer(j.context(), j.Speech.providers, j.Speech.credentials, j.Config, preferKey)
}

// Renews the Grok sign in of the profile after xAI refused a call made with it
func (j *Job) RenewXAI(ctx context.Context) error {
	return web.RenewXAI(ctx, j.Speech.providers, j.Speech.credentials, j.Config)
}
