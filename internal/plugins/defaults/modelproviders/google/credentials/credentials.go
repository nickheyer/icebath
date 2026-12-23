package credentials

import (
	"cmp"
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/codeassist"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/release"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// accountKind classifies a named Google account by explicit account_type or stored credential fields.
// Unconfigured accounts (account.Name == "") return "".
func accountKind(account credentials.Account) string {
	if account.Name == "" {
		return ""
	}
	return fieldsKind(account.Fields)
}

// fieldsKind classifies stored Google account fields: an explicit account_type, otherwise Antigravity for a borrowed Antigravity sign-in,
// Vertex AI for a service account key, Antigravity for stored OAuth tokens, and an API key for anything else.
func fieldsKind(fields config.View) string {
	if t := strings.ToLower(strings.TrimSpace(fields.GetString(googleconfig.AccountType))); t != "" {
		return t
	}
	switch {
	case strings.TrimSpace(fields.GetString(providerconfig.Program)) == googleconfig.AntigravityProgram:
		return googleconfig.TypeAntigravity
	case strings.TrimSpace(fields.GetString(googleconfig.CredentialsPath)) != "":
		return googleconfig.TypeVertex
	case strings.TrimSpace(fields.GetString(codeassist.RefreshToken)) != "" ||
		strings.TrimSpace(fields.GetString(codeassist.AccessToken)) != "":
		return googleconfig.TypeAntigravity
	default:
		return googleconfig.TypeAPIKey
	}
}

// routeAccount returns the stored fields of the account route was resolved for on the Google provider whose settings are settings: the
// provider's own account, or, when the provider has no accounts of its own outside the default profile, the default profile's account it
// borrows. It reports false when route names no account or the account is not stored.
func routeAccount(settings config.View, route provider.Route) (config.View, bool) {
	if route.Account == "" {
		return config.View{}, false
	}
	accounts := settings.View(providerconfig.Accounts)
	if cfg := settings.Config(); cfg != nil && len(accounts.Names()) == 0 && cfg.Profile() != "" && cfg.Profile() != profile.Default {
		accounts = cfg.In(profile.Default).View(settings.Prefix()).View(providerconfig.Accounts)
	}
	fields := accounts.View(route.Account)
	return fields, fields.Exists()
}

// IsAntigravityRoute reports whether route, a Google OAuth route of the provider whose settings are settings, belongs to an Antigravity
// sign-in rather than a standard Code Assist one. The account the route was resolved for decides, classified the way the credential
// sources classify it, so an account keeps its own kind of requests whatever address CLOUD_CODE_URL, CODE_ASSIST_ENDPOINT or the base
// URL setting gives it. A route without a stored account decides by whether its address is the Antigravity host.
func IsAntigravityRoute(settings config.View, route provider.Route) bool {
	if fields, ok := routeAccount(settings, route); ok {
		return fieldsKind(fields) == googleconfig.TypeAntigravity
	}
	return googleconfig.IsAntigravityHost(route.BaseURL)
}

// apiKeySource resolves Google AI Studio and Vertex AI Express API keys for API-key accounts and env fallbacks.
type apiKeySource struct{}

func (apiKeySource) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != googleconfig.Name {
		return credentials.Credential{}, false
	}
	if kind := accountKind(account); kind != "" && kind != googleconfig.TypeAPIKey {
		return credentials.Credential{}, false
	}
	return account.Lookup(providerconfig.APIKeyField, googleconfig.GoogleAPIKeyEnv, googleconfig.GeminiAPIKeyEnv)
}

// Client is the OAuth client used for Antigravity and Code Assist sign-in flows, built on first use.
var Client = sync.OnceValue(func() codeassist.Client {
	return codeassist.Client{
		Spec:           googleconfig.Name,
		Program:        googleconfig.AntigravityProgram,
		ID:             googleconfig.ClientID(),
		Secret:         googleconfig.ClientSecret(),
		Scopes:         googleconfig.Scopes,
		Host:           googleconfig.CallbackHost(),
		Port:           googleconfig.CallbackPort(),
		Path:           googleconfig.CallbackPath(),
		Consent:        true,
		Plain:          true,
		RequestHeaders: headers(""),
	}
})

// codeAssistClient is the OAuth client used for standard Google Code Assist sign-ins, built on first use.
var codeAssistClient = sync.OnceValue(func() codeassist.Client {
	return codeassist.Client{
		Spec:    googleconfig.Name,
		Program: "Google Code Assist",
		ID:      googleconfig.ClientID(),
		Secret:  googleconfig.ClientSecret(),
		Scopes:  googleconfig.Scopes,
		Host:    googleconfig.CallbackHost(),
		Port:    googleconfig.CallbackPort(),
		Path:    googleconfig.CallbackPath(),
		Consent: true,
	}
})

// Client metadata sent during Antigravity and Code Assist account setup, built on first use.
var (
	antigravityMetadata = sync.OnceValue(func() map[string]any { return map[string]any{"ideType": "ANTIGRAVITY"} })
	codeAssistMetadata  = sync.OnceValue(func() map[string]any {
		return map[string]any{"ideType": "IDE_UNSPECIFIED", "platform": "PLATFORM_UNSPECIFIED", "pluginType": "GEMINI"}
	})
)

var latestRelease = release.Latest

// UserAgent returns the Antigravity Hub User-Agent header, using setting if non-empty or discovering the latest release.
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

// Setting gives an explicit Antigravity User-Agent identity: the dedicated setting, otherwise the provider's additional User-Agent header.
// An empty result requests automatic release discovery, without doing any I/O while settings are inspected.
func Setting(settings config.View) string {
	if agent := strings.TrimSpace(settings.GetString(googleconfig.UserAgent)); agent != "" {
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
	client := Client()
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
	if agent := signInString(settings, googleconfig.UserAgent); agent != "" {
		return agent
	}
	var extra map[string]string
	if yaml.Unmarshal([]byte(settings[providerconfig.ExtraHeaders]), &extra) == nil {
		return Agent(extra)
	}
	return ""
}

func customAssistBase(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	lower := strings.ToLower(base)
	if strings.Contains(lower, googleconfig.StudioHost) || strings.Contains(lower, googleconfig.VertexHost) {
		return ""
	}
	return base
}

func assistBaseURL(account credentials.Account, envVar, fallback string) string {
	if account.Fields.Config() != nil {
		if v, ok := account.Fields.LookupEnv(envVar); ok && strings.TrimSpace(v) != "" {
			return strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	if account.Provider.Address.Set {
		if base := customAssistBase(account.Provider.Address.Read); base != "" {
			return base
		}
	}
	return fallback
}

func signInAssistBase(p *credentials.Prompter, envVar, fallback string) string {
	if p != nil {
		if base := customAssistBase(signInString(p.Settings, providerconfig.BaseURL)); base != "" {
			return base
		}
		if p.Env != nil {
			if v := strings.TrimRight(strings.TrimSpace(p.Env(envVar)), "/"); v != "" {
				return v
			}
		}
	}
	return fallback
}

// API constructs the Antigravity Code Assist API configuration with optional base URL and User-Agent overrides.
func API(base, agent string) codeassist.API {
	return codeassist.API{
		Spec:           googleconfig.Name,
		Program:        googleconfig.AntigravityProgram,
		Base:           cmp.Or(strings.TrimSpace(base), googleconfig.AntigravityBaseURL),
		RequestHeaders: headers(agent),
		Metadata:       antigravityMetadata(),
		LoadMode:       "FULL_ELIGIBILITY_CHECK",
		PollEvery:      time.Second,
		Polls:          30,
		Plain:          true,
	}
}

// CodeAssistAPI constructs the standard Google Code Assist API configuration with an optional base URL override.
func CodeAssistAPI(base string) codeassist.API {
	return codeassist.API{
		Spec:      googleconfig.Name,
		Program:   "Google Code Assist",
		Base:      cmp.Or(strings.TrimSpace(base), googleconfig.CodeAssistBaseURL),
		Metadata:  codeAssistMetadata(),
		PollEvery: time.Second,
		Polls:     30,
	}
}

// codeAssistKind manages standard Google Code Assist OAuth accounts under the google provider, built on first use.
var codeAssistKind = sync.OnceValue(func() codeassist.Kind {
	return codeassist.Kind{
		Client: codeAssistClient(),
		Rules:  codeassist.Rules{Placeholders: googleconfig.Placeholders, Fallback: codeassist.FreeTier, FreeWithoutProject: true},
		Match: func(account credentials.Account) bool {
			return accountKind(account) == googleconfig.TypeCodeAssist
		},
		BaseURL: func(account credentials.Account) string {
			return assistBaseURL(account, googleconfig.CodeAssistBaseURLEnv, googleconfig.CodeAssistBaseURL)
		},
		API: func(account credentials.Account) codeassist.API {
			return CodeAssistAPI(assistBaseURL(account, googleconfig.CodeAssistBaseURLEnv, googleconfig.CodeAssistBaseURL))
		},
		Wanted: func(account credentials.Account) string {
			return strings.TrimSpace(account.Provider.Settings.GetString(googleconfig.Project))
		},
		ForSignIn: func(p *credentials.Prompter) (codeassist.Client, codeassist.API, string) {
			return codeAssistClient(),
				CodeAssistAPI(signInAssistBase(p, googleconfig.CodeAssistBaseURLEnv, googleconfig.CodeAssistBaseURL)),
				signInString(p.Settings, googleconfig.Project)
		},
	}
})

// antigravityKind manages Antigravity OAuth accounts under the google provider, built on first use.
var antigravityKind = sync.OnceValue(func() codeassist.Kind {
	return codeassist.Kind{
		Client: Client(),
		Rules:  codeassist.Rules{Placeholders: googleconfig.Placeholders, Fallback: codeassist.FreeTier},
		Match: func(account credentials.Account) bool {
			return accountKind(account) == googleconfig.TypeAntigravity
		},
		BaseURL: func(account credentials.Account) string {
			return assistBaseURL(account, googleconfig.AntigravityBaseURLEnv, googleconfig.AntigravityBaseURL)
		},
		AccountClient: func(account credentials.Account) codeassist.Client {
			return oauthClient(Setting(account.Provider.Settings))
		},
		API: func(account credentials.Account) codeassist.API {
			return API(assistBaseURL(account, googleconfig.AntigravityBaseURLEnv, googleconfig.AntigravityBaseURL),
				Setting(account.Provider.Settings))
		},
		Wanted: func(account credentials.Account) string {
			return strings.TrimSpace(account.Provider.Settings.GetString(googleconfig.Project))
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
			return oauthClient(agent),
				API(signInAssistBase(p, googleconfig.AntigravityBaseURLEnv, googleconfig.AntigravityBaseURL), agent),
				signInString(p.Settings, googleconfig.Project)
		},
	}
})

// antigravityBorrowed handles local Antigravity installations on the same machine, built on first use.
var antigravityBorrowed = sync.OnceValue(func() *codeassist.Borrowed {
	return &codeassist.Borrowed{Kind: antigravityKind(), Importer: Importer()}
})

func Register(registry *credentials.Registry) {
	registry.Register(apiKeySource{})
	registry.Register(codeassist.Source{Kind: codeAssistKind()})
	registry.Register(codeassist.Source{Kind: antigravityKind()})
	registry.Register(antigravityBorrowed())
	registry.Register(newVertexSource())
}

// CodeAssistSignIn authenticates a Google account for Google Code Assist.
var CodeAssistSignIn = credentials.SignIn{
	Spec:     googleconfig.Name,
	Title:    "Google Code Assist sign-in",
	About:    "Sign in with Google for Code Assist",
	Type:     googleconfig.CodeAssistSignInType,
	Loopback: true,
	Attended: true,
	Run: func(p *credentials.Prompter) (credentials.Signed, error) {
		p.Say("Signing in to your Google account for Code Assist.")
		signed, err := codeAssistKind().SignIn(p, signInString(p.Settings, googleconfig.SignInFlow),
			CodeAssistAPI(signInAssistBase(p, googleconfig.CodeAssistBaseURLEnv, googleconfig.CodeAssistBaseURL)),
			signInString(p.Settings, googleconfig.Project))
		if err != nil {
			return credentials.Signed{}, err
		}
		if signed.Fields == nil {
			signed.Fields = map[string]any{}
		}
		signed.Fields[googleconfig.AccountType] = googleconfig.TypeCodeAssist
		return signed, nil
	},
}

// AntigravitySignIn authenticates a Google account using Antigravity's OAuth flow.
var AntigravitySignIn = credentials.SignIn{
	Spec:     googleconfig.Name,
	Title:    "Google Antigravity sign-in",
	About:    "Sign in with Google AI Pro or Ultra via Antigravity",
	Type:     googleconfig.AntigravitySignInType,
	Loopback: true,
	Attended: true,
	Run: func(p *credentials.Prompter) (credentials.Signed, error) {
		p.Say("Signing in to your Google account for Antigravity so requests use your Google AI plan.")
		agent := signInAgent(p.Settings)
		signin := antigravityKind()
		signin.Client = oauthClient(agent)
		signed, err := signin.SignIn(p, signInString(p.Settings, googleconfig.SignInFlow),
			API(signInAssistBase(p, googleconfig.AntigravityBaseURLEnv, googleconfig.AntigravityBaseURL), agent),
			signInString(p.Settings, googleconfig.Project))
		if err != nil {
			return credentials.Signed{}, err
		}
		if signed.Fields == nil {
			signed.Fields = map[string]any{}
		}
		signed.Fields[googleconfig.AccountType] = googleconfig.TypeAntigravity
		return signed, nil
	},
}

// AntigravityBorrowed imports and refreshes the Antigravity sign-in of the computer icebath runs on without modifying Antigravity's own
// files. It is built on first use.
var AntigravityBorrowed = sync.OnceValue(func() credentials.SignIn {
	base := antigravityBorrowed().SignIn("Antigravity sign-in on the icebath computer", googleconfig.AntigravityBorrowedType)
	base.About = "Borrow the Antigravity sign-in of the computer icebath runs on"
	run := base.Run
	base.Run = func(p *credentials.Prompter) (credentials.Signed, error) {
		signed, err := run(p)
		if err != nil {
			return credentials.Signed{}, err
		}
		if signed.Fields == nil {
			signed.Fields = map[string]any{}
		}
		signed.Fields[googleconfig.AccountType] = googleconfig.TypeAntigravity
		return signed, nil
	}
	return base
})

// SignIns returns the sign-in flows for Google accounts.
func (apiKeySource) SignIns() []credentials.SignIn {
	sa := VertexServiceAccount
	sa.Elsewhere = "Authenticate to Vertex AI through Google Cloud. Run gcloud auth application-default login on the computer icebath runs " +
		"on, or sign in with the Vertex AI service account key method."
	return []credentials.SignIn{CodeAssistSignIn, AntigravitySignIn, AntigravityBorrowed(), sa, VertexIAM}
}
