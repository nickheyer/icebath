package credentials

import (
	"cmp"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	geminicliconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Model Gemini CLI names in the user agent of the calls that set an account up, before any model is picked
const setupModel = "gemini-2.5-pro"

// Gemini CLI's sign-in, as icebath signs in with it
var Client = codeassist.Client{Spec: geminicliconfig.Name, Program: geminicliconfig.Program, ID: geminicliconfig.ClientID,
	Secret: geminicliconfig.ClientSecret, Scopes: geminicliconfig.Scopes, Host: "127.0.0.1", Path: geminicliconfig.CallbackPath,
	CodePage: geminicliconfig.CodePage, Consent: true}

// What Gemini CLI says of itself when it sets an account up
var metadata = map[string]any{"ideType": "IDE_UNSPECIFIED", "platform": "PLATFORM_UNSPECIFIED", "pluginType": "GEMINI"}

// Gemini CLI's rules of a setup: the free tier is onboarded without a project
var rules = codeassist.Rules{FreeWithoutProject: true}

// UserAgent of a call Gemini CLI makes for the model, as it writes its own, icebath named where it names the surface it runs in
func UserAgent(model string) string {
	return fmt.Sprintf("GeminiCLI/%s/%s (%s; %s; icebath)", geminicliconfig.Version, cmp.Or(strings.TrimSpace(model), setupModel), platform(),
		arch())
}

// Name of this computer's system as Node gives it, which Gemini CLI reports
func platform() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

// Name of this computer's processor as Node gives it
func arch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "386":
		return "ia32"
	}
	return runtime.GOARCH
}

// API is Google's Code Assist API at the address given, the default one for none, as Gemini CLI calls it
func API(base string) codeassist.API {
	return codeassist.API{Spec: geminicliconfig.Name, Program: geminicliconfig.Program, Base: cmp.Or(strings.TrimSpace(base), geminicliconfig.BaseURL),
		Headers: map[string]string{"User-Agent": UserAgent(setupModel)}, Metadata: metadata, PollEvery: 5 * time.Second, Polls: 120}
}

// What accounts of the kind are signed in and set up with
var kind = codeassist.Kind{Client: Client, Rules: rules,
	API: func(account credentials.Account) codeassist.API { return API(account.Provider.Spec.BaseURL) },
	Wanted: func(account credentials.Account) string {
		return Wanted(account.Provider.Settings.GetString(geminicliconfig.Project), account.Fields.Getenv)
	}}

// Wanted is the Google Cloud project the user asks for: the provider's setting, otherwise the one the variables Gemini CLI reads name
func Wanted(setting string, getenv func(string) string) string {
	if project := strings.TrimSpace(setting); project != "" {
		return project
	}
	for _, name := range geminicliconfig.ProjectEnv {
		if project := strings.TrimSpace(getenv(name)); project != "" {
			return project
		}
	}
	return ""
}

// The accounts that use the sign-in Gemini CLI keeps on this computer
var borrowed = &codeassist.Borrowed{Kind: kind, Importer: Importer}

func Register(registry *credentials.Registry) {
	registry.Register(codeassist.Source{Kind: kind})
	registry.Register(borrowed)
}

// SignIn signs a Google account in as Gemini CLI does, through a browser that comes back to icebath or with a code Google shows, as the
// provider's sign-in setting and the computer allow, and sets up its Code Assist
var SignIn = credentials.SignIn{Spec: geminicliconfig.Name, Title: "Google account with Google AI Pro or Ultra", Type: geminicliconfig.SignInType,
	Run: func(p *credentials.Prompter) (credentials.Signed, error) {
		getenv := p.Env
		if getenv == nil {
			getenv = func(string) string { return "" }
		}
		p.Say("")
		p.Say("Signing in to your Google account as Gemini CLI does, so its requests count against your Google AI plan.")
		return kind.SignIn(p, p.Settings[geminicliconfig.SignInFlow], API(p.Settings[providerconfig.BaseURL]),
			Wanted(p.Settings[geminicliconfig.Project], getenv))
	}}

// Borrowed uses the sign-in Gemini CLI keeps on this computer, which icebath reads and renews on its own and never changes
var Borrowed = borrowed.SignIn("Gemini CLI sign-in on this computer", geminicliconfig.BorrowedType)
