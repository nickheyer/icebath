package credentials

import (
	"cmp"
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/release"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Antigravity's sign-in, as icebath signs in with it
var Client = codeassist.Client{Spec: antigravityconfig.Name, Program: antigravityconfig.Program, ID: antigravityconfig.ClientID,
	Secret: antigravityconfig.ClientSecret, Scopes: antigravityconfig.Scopes, Host: antigravityconfig.CallbackHost,
	Port: antigravityconfig.CallbackPort, Path: antigravityconfig.CallbackPath, Consent: true, Plain: true,
	RequestHeaders: headers("")}

// What Antigravity says of itself when it sets an account up
var metadata = map[string]any{"ideType": "ANTIGRAVITY"}

// Antigravity's rules of a setup: placeholder projects stand for none, and an account Google offers no tier first joins the free one
var rules = codeassist.Rules{Placeholders: antigravityconfig.Placeholders, Fallback: codeassist.FreeTier}

var latestRelease = release.Latest

// UserAgent is the user agent of Antigravity's hub on this computer, as its requests carry it: the setting's when it gives one
func UserAgent(ctx context.Context, env httpx.Env, setting string) string {
	if agent := strings.TrimSpace(setting); agent != "" {
		return agent
	}
	identity := latestRelease(ctx, env)
	return fmt.Sprintf("antigravity/hub/%s (aidev_client; os_type=%s; arch=%s; cl=%s)", identity.Version, runtime.GOOS, runtime.GOARCH,
		identity.Changelist)
}

func headers(agent string) codeassist.RequestHeaders {
	return func(ctx context.Context, env httpx.Env) map[string]string {
		return map[string]string{"User-Agent": UserAgent(ctx, env, agent)}
	}
}

// Setting gives an explicit identity: the dedicated setting, otherwise the provider's additional User-Agent header.
// An empty result requests automatic release discovery, without doing any I/O while settings are inspected.
func Setting(settings config.View) string {
	if agent := strings.TrimSpace(settings.GetString(antigravityconfig.UserAgent)); agent != "" {
		return agent
	}
	added, _ := (provider.Spec{}).Additional(settings, "", true, false)
	return Agent(added.Header())
}

// Agent reads a User-Agent header regardless of its capitalization.
func Agent(header map[string]string) string {
	for name, value := range header {
		if strings.EqualFold(name, "User-Agent") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func oauthClient(agent string) codeassist.Client {
	client := Client
	client.RequestHeaders = headers(agent)
	return client
}

func signInString(settings map[string]string, key string) string {
	raw := strings.TrimSpace(settings[key])
	if raw == "" {
		return ""
	}
	var decoded string
	if yaml.Unmarshal([]byte(raw), &decoded) == nil {
		return strings.TrimSpace(decoded)
	}
	return raw
}

func signInAgent(settings map[string]string) string {
	if agent := signInString(settings, antigravityconfig.UserAgent); agent != "" {
		return agent
	}
	var extra map[string]string
	if yaml.Unmarshal([]byte(settings[providerconfig.ExtraHeaders]), &extra) == nil {
		return Agent(extra)
	}
	return ""
}

// API is the Code Assist API at the address given, Antigravity's for none, called with the user agent given, Antigravity's for none
func API(base, agent string) codeassist.API {
	return codeassist.API{Spec: antigravityconfig.Name, Program: antigravityconfig.Program, Base: cmp.Or(strings.TrimSpace(base),
		antigravityconfig.BaseURL), RequestHeaders: headers(agent), Metadata: metadata,
		LoadMode: "FULL_ELIGIBILITY_CHECK", PollEvery: time.Second, Polls: 30, Plain: true}
}

// What accounts of the kind are signed in and set up with
var kind = codeassist.Kind{Client: Client, Rules: rules,
	AccountClient: func(account credentials.Account) codeassist.Client {
		return oauthClient(Setting(account.Provider.Settings))
	},
	API: func(account credentials.Account) codeassist.API {
		return API(account.Provider.Spec.BaseURL, Setting(account.Provider.Settings))
	},
	Wanted: func(account credentials.Account) string {
		return strings.TrimSpace(account.Provider.Settings.GetString(antigravityconfig.Project))
	},
	Headers: func(account credentials.Account) map[string]string {
		// Only explicit settings belong on the route. The default is resolved when each request is sent.
		if agent := Setting(account.Provider.Settings); agent != "" {
			return map[string]string{"User-Agent": agent}
		}
		return nil
	},
	ForSignIn: func(p *credentials.Prompter) (codeassist.Client, codeassist.API, string) {
		agent := signInAgent(p.Settings)
		return oauthClient(agent), API(signInString(p.Settings, providerconfig.BaseURL), agent), signInString(p.Settings, antigravityconfig.Project)
	}}

// The accounts that use the sign-in Antigravity keeps on this computer
var borrowed = &codeassist.Borrowed{Kind: kind, Importer: Importer}

func Register(registry *credentials.Registry) {
	registry.Register(codeassist.Source{Kind: kind})
	registry.Register(borrowed)
}

// SignIn signs a Google account in as Antigravity does, through a browser that comes back to icebath or by pasting the address the browser
// ends on, as the provider's sign-in setting and the computer allow, and sets up its Code Assist
var SignIn = credentials.SignIn{Spec: antigravityconfig.Name, Title: "Google account with Google AI Pro or Ultra", Type: antigravityconfig.SignInType,
	Run: func(p *credentials.Prompter) (credentials.Signed, error) {
		p.Say("")
		p.Say("Signing in to your Google account as Antigravity does, so its requests count against your Google AI plan.")
		agent := signInAgent(p.Settings)
		signin := kind
		signin.Client = oauthClient(agent)
		return signin.SignIn(p, signInString(p.Settings, antigravityconfig.SignInFlow),
			API(signInString(p.Settings, providerconfig.BaseURL), agent),
			signInString(p.Settings, antigravityconfig.Project))
	}}

// Borrowed uses the sign-in Antigravity keeps on this computer, which icebath reads and renews on its own and never changes
var Borrowed = borrowed.SignIn("Antigravity sign-in on this computer", antigravityconfig.BorrowedType)
