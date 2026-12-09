package security

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cast"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// What makes the browser the agent drives unsafe: one reached unencrypted with nothing to sign in to, flags that take its guards down, your
// own sign-ins handed to it, and private addresses opened by one that runs elsewhere
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "browser.attach", Title: "The browser the agent joins", Run: attach},
		{Name: "browser.flags", Title: "Browser flags", Run: flags},
		{Name: "browser.profile", Title: "Your sign-ins in the browser", Run: profile},
		{Name: "browser.private", Title: "Private pages opened elsewhere", Run: private},
	}
}

// Whether the agent drives a browser of another computer over plain HTTP or WebSocket: that port takes no password, so whoever reaches it
// drives the browser too, and every page the agent reads crosses the network unencrypted
func attach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := strings.TrimSpace(cfg.GetString(browserconfig.CDPURL))
	if address == "" || !security.Cleartext(address) {
		return nil, nil
	}
	// The finding names the address as the settings write it, as Status and Doctor do, so a ${NAME} reference shows in place of the key
	// that its variable holds
	written := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(browserconfig.CDPURL))), address)
	return []security.Finding{{Severity: security.High, Title: "The agent controls a remote browser over plain HTTP",
		About: "The browser address is " + security.Shown(written) + ". Its debugging port has no password, so anyone who can reach it " +
			"controls that browser and its sign-ins, and pages cross the network unencrypted.",
		Fix: "Use an SSH tunnel to the browser's 127.0.0.1 port, and set the tunnel address in /browser."}}, nil
}

// Flags of Chromium that take its guards down, by how serious each is
var (
	serious = regexp.MustCompile(`(?i)^--(?:disable-web-security|ignore-certificate-errors|allow-running-insecure-content|` +
		`remote-allow-origins=\*)$`)
	debugging = regexp.MustCompile(`(?i)^--remote-debugging-address=(.+)$`)
	sandboxed = regexp.MustCompile(`(?i)^--(?:no-sandbox|disable-setuid-sandbox)$`)
)

// Flags added to every Chromium start that take its guards down: pages reading any site as you, certificates unchecked, the debugging port
// open to the network, or the sandbox that keeps a page from the computer
func flags(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(browserconfig.ChromiumArgs)
	var high, medium []string
	for _, flag := range listed {
		flag = strings.TrimSpace(flag)
		if m := debugging.FindStringSubmatch(flag); m != nil && security.Listening(m[1]) || serious.MatchString(flag) {
			high = append(high, flag)
		} else if sandboxed.MatchString(flag) {
			medium = append(medium, flag)
		}
	}
	var out []security.Finding
	remove := func(gone []string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(listed), func(flag string) bool { return slices.Contains(gone, strings.TrimSpace(flag)) })
			if err := cfg.Set(browserconfig.ChromiumArgs, kept); err != nil {
				return "", err
			}
			return "Took " + strings.Join(gone, " ") + " out of Flags. The browser starts without them next time.", nil
		}
	}
	if len(high) > 0 {
		out = append(out, security.Finding{Key: "guards", Severity: security.High, Title: "Browser flags disable its protections",
			About: "The browser flags include " + strings.Join(high, " ") + ". A page opened by the agent could read other sites as you or impersonate " +
				"any site, or anyone on the network could control the browser.",
			Fix:     "Remove them from Flags under Advanced in /browser.",
			Repairs: "Takes " + strings.Join(high, " ") + " out of Flags.", Repair: remove(high)})
	}
	if len(medium) > 0 {
		out = append(out, security.Finding{Key: "sandbox", Severity: security.Medium, Title: "The browser runs without its sandbox",
			About: "The browser flags include " + strings.Join(medium, " ") + ", so a page that escapes Chromium can act on this computer as you.",
			Fix: "Remove them from Flags under Advanced in /browser, and run icebath as a regular user so Chromium's sandbox " +
				"works.",
			Repairs: "Takes " + strings.Join(medium, " ") + " out of Flags.", Repair: remove(medium)})
	}
	return out, nil
}

// Whether the agent browses with a copy of your own browser profile: a page that tricks it acts on every site you are signed in to, as you
func profile(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(browserconfig.UseRealProfile) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The agent browses with your own sign-ins",
		About: "Profile is on, so the agent uses a copy of your browser profile. A prompt injection could act as you on every " +
			"site you are signed in to, including mail and banks.",
		Fix:     "Turn Profile off in /browser, and sign the agent's browser in to the sites it needs alone.",
		Repairs: "Turns Profile off.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(browserconfig.UseRealProfile, false); err != nil {
				return "", err
			}
			return "The agent now uses its own browser profile.", nil
		}}}, nil
}

// Whether a browser that runs elsewhere, such as a cloud browser, may open the local and private addresses of this computer's network,
// which a page that tricks the agent reaches through it
func private(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(browserconfig.PrivateURLs) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "A browser off this computer may open your private network",
		About: "Private is on in the browser settings, so a prompt injection could make the agent open addresses on your network, " +
			"such as a router or a service with no password, and read them.",
		Fix:     "Turn Private off under Advanced in /browser.",
		Repairs: "Turns Private off.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(browserconfig.PrivateURLs, false); err != nil {
				return "", err
			}
			return "A browser off this computer no longer opens private addresses.", nil
		}}}, nil
}
