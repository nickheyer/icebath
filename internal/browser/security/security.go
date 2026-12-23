package security

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cast"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register registers browser security checks for unencrypted CDP, unsafe flags, real profiles, and private URLs.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "browser.attach", Title: "Remote browser connection", Run: attach},
		{Name: "browser.flags", Title: "Browser flags", Run: flags},
		{Name: "browser.profile", Title: "Browser profile sign-ins", Run: profile},
		{Name: "browser.private", Title: "Private network access", Run: private},
	}
}

// attach checks whether the configured remote CDP address uses unencrypted HTTP or WebSocket.
func attach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := strings.TrimSpace(cfg.GetString(browserconfig.CDPURL))
	if address == "" || !security.Cleartext(address) {
		return nil, nil
	}
	// Report the configured value so ${VAR} references remain masked.
	written := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(browserconfig.CDPURL))), address)
	return []security.Finding{{Severity: security.High, Title: "Agent controls a remote browser over plain HTTP",
		About: "The browser address is " + security.Shown(written) + ". Its debugging port has no authentication, so anyone who can reach it " +
			"controls that browser and its sessions while traffic crosses the network unencrypted.",
		Fix: "Use an SSH tunnel to the browser's 127.0.0.1 port, and set the tunnel address in /browser."}}, nil
}

// Chromium flags grouped by severity.
var (
	serious = lazyRegexp(`(?i)^--(?:disable-web-security|ignore-certificate-errors|allow-running-insecure-content|` +
		`remote-allow-origins=\*)$`)
	debugging = lazyRegexp(`(?i)^--remote-debugging-address=(.+)$`)
	sandboxed = lazyRegexp(`(?i)^--(?:no-sandbox|disable-setuid-sandbox)$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// flags checks browser.chromium_args for flags that disable security or sandbox protections.
func flags(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(browserconfig.ChromiumArgs)
	var high, medium []string
	seriousPattern := serious()
	debugPattern := debugging()
	sandboxPattern := sandboxed()
	for _, flag := range listed {
		flag = strings.TrimSpace(flag)
		if m := debugPattern.FindStringSubmatch(flag); m != nil && security.Listening(m[1]) || seriousPattern.MatchString(flag) {
			high = append(high, flag)
		} else if sandboxPattern.MatchString(flag) {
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
			return "Removed " + strings.Join(gone, " ") + " from Flags. Restart the browser to apply.", nil
		}
	}
	if len(high) > 0 {
		out = append(out, security.Finding{Key: "guards", Severity: security.High, Title: "Browser flags disable security protections",
			About: "Browser flags include " + strings.Join(high, " ") + ". Pages opened by the agent could bypass same-origin checks, trust " +
				"invalid certificates, or expose the debugging port.",
			Fix:     "Remove them from Flags under Advanced in /browser.",
			Repairs: "Removes " + strings.Join(high, " ") + " from Flags.", Repair: remove(high)})
	}
	if len(medium) > 0 {
		out = append(out, security.Finding{Key: "sandbox", Severity: security.Medium, Title: "Browser runs without its sandbox",
			About: "Browser flags include " + strings.Join(medium, " ") + ", allowing a compromised renderer to access the host as your user.",
			Fix: "Remove them from Flags under Advanced in /browser, and run icebath as a regular user so Chromium's sandbox " +
				"works.",
			Repairs: "Removes " + strings.Join(medium, " ") + " from Flags.", Repair: remove(medium)})
	}
	return out, nil
}

// profile checks whether the agent shares a copy of the user's own browser profile.
func profile(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(browserconfig.UseRealProfile) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Agent browses with your personal sign-ins",
		About: "Profile is enabled, so the agent uses a copy of your browser profile. A prompt injection could act as you on " +
			"signed-in sites including email and banking.",
		Fix:     "Disable Profile in /browser and sign the agent's browser in only to needed sites.",
		Repairs: "Disables Profile.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(browserconfig.UseRealProfile, false); err != nil {
				return "", err
			}
			return "The agent now uses an isolated browser profile.", nil
		}}}, nil
}

// private checks whether remote browsers are allowed to access local and private network addresses.
func private(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(browserconfig.PrivateURLs) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Remote browsers can access your private network",
		About:   "Private is enabled in browser settings, so a prompt injection could make the agent access local routers or internal services.",
		Fix:     "Disable Private under Advanced in /browser.",
		Repairs: "Disables Private.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(browserconfig.PrivateURLs, false); err != nil {
				return "", err
			}
			return "Remote browsers can no longer open private addresses.", nil
		}}}, nil
}
