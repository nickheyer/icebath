// The browser tools: browser_exec runs the model's Python against a real browser, browser_cdp and browser_dialog reach a browser attached
// over DevTools, browser_vault fills what the user saved into the page
package tools

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	sessionstore "github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/vault"
)

// Names of the browser tools, which the views in a window name too
const (
	Exec   = "browser_exec"
	CDP    = "browser_cdp"
	Dialog = "browser_dialog"
	Vault  = "browser_vault"
)

type registrant struct {
	// Tools of the session, asked whether it is offered vision_analyze
	registry *tools.Registry
	config   *config.Config
	browser  *browser.Browser
	desktop  *botdesktop.Desktop
	terminal *terminal.Terminal
	vault    *vault.Vault
	packages *packages.Packages

	live        liveOverrides
	launcher    launcher
	lightpanda  lightpandas
	sessions    sessions
	sandbox     sandboxes
	supervisors supervisors
	execs       execSessions
	exec        execState
	real        realLocks
}

// The browser host of the plugin: what /browser and `icebath browser` reach
type Browser struct{ r *registrant }

func Register(registry *tools.Registry, stores *sessionstore.Registry, profiles *profile.Registry, cfg *config.Config, host *browser.Browser,
	desktop *botdesktop.Desktop, term *terminal.Terminal, safe *vault.Vault, pm *packages.Packages) *Browser {
	r := &registrant{registry: registry, config: cfg, browser: host, desktop: desktop, terminal: term, vault: safe, packages: pm,
		live: liveOverrides{}, launcher: newLauncher(), lightpanda: lightpandas{servers: map[string]*lightpandaServer{}, probed: map[string]bool{}},
		sessions: newSessions(), sandbox: newSandboxes(), supervisors: newSupervisors(), execs: newExecSessions(), exec: newExecState()}
	registry.Register(r)
	profiles.Register(r)
	stores.OnRelease(func(ctx context.Context, session string) { r.cleanupTask(ctx, r.config, session) })
	b := &Browser{r: r}
	cfg.Guard(browserconfig.CDPURL, b.guard())
	return b
}

// Owner of the address of your own browser: every write of it a user asks for attaches to it, or with none disconnects, as the page of
// Browser does. The address written is kept and shown as it is, ${NAME} and all, and the browser tools drive the address it comes to
func (b *Browser) guard() config.Guard {
	return config.Guard{Write: func(cfg *config.Config, _ string, value any) (bool, error) {
		written, _ := value.(string)
		address, _ := cfg.Expanded(written).(string)
		if strings.TrimSpace(address) == "" {
			_, _, err := b.Disconnect(context.Background(), cfg)
			return true, err
		}
		b.Attach(context.Background(), cfg, address, written)
		return false, nil
	}}
}

func (r *registrant) Tools() []tools.Def {
	attached := func(env *tools.Env) bool { return r.overrideRaw(env.Config) != "" }
	return []tools.Def{
		{
			Name:    Exec,
			Toolset: "browser-use",
			Title:   "Browser",
			About:   "Open web pages in a browser, click, type and fill in forms",
			Group:   "Browser",
			Icon:    tools.IconFetch,
			Subject: "code",
			Shown:   shownExec,
			Schema:  r.execSchema(nil),
			Dynamic: r.execSchema,
			Handler: r.execute,
			// A script that ran changed the page, and a red script or a page that timed out is its ordinary output
			Effect:    tools.Mutates,
			Fallible:  true,
			Untrusted: true,
			// timeout_s stops it, up to its own limit
			Timeout: -1,
			Search:  tools.Listed,
			Live:    true,
			// The model's Python on this computer is running commands by another name: a session without the terminal never regains it here
			Runs: tools.RunsCode,
			// What a script prints of the pages it drives is long text, so a cut keeps its start
			Preview: tools.Preview{Long: true},
		},
		{
			Name:      CDP,
			Toolset:   "browser-cdp",
			Title:     "Browser command",
			About:     "Send low-level commands to the browser you connected",
			Group:     "Browser",
			Icon:      tools.IconFetch,
			Subject:   "method",
			Shown:     shownCDP,
			Schema:    r.cdpSchema(nil),
			Dynamic:   r.cdpSchema,
			Handler:   r.cdp,
			Check:     attached,
			Lacks:     unattached,
			Untrusted: true,
			Search:    tools.Listed,
			Live:      true,
		},
		{
			Name:      Dialog,
			Toolset:   "browser-cdp",
			Title:     "Page pop-up",
			About:     "Answer a pop-up that blocks a page in the browser you connected",
			Group:     "Browser",
			Icon:      tools.IconAsk,
			Subject:   "action",
			Schema:    dialogSchema(),
			Handler:   r.dialog,
			Check:     attached,
			Lacks:     unattached,
			Effect:    tools.Mutates,
			Untrusted: true,
			Search:    tools.Listed,
			Live:      true,
		},
		{
			Name:    Vault,
			Toolset: "browser",
			Title:   "Autofill",
			About:   "Fill your saved accounts, codes and cards into a web page",
			Group:   "Browser",
			Icon:    tools.IconWrite,
			Subject: "action",
			Schema:  r.vaultSchema(nil),
			Dynamic: r.vaultSchema,
			Handler: r.vaultTool,
			Effect:  tools.Mutates,
			Search:  tools.Rare,
			Live:    true,
		},
	}
}

// Closes the browsers of the turn's task as it ends, unless browser.headed keeps the window for someone watching
func (r *registrant) Ended(env *tools.Env, session string) {
	if session == "" || headed(env.Config) {
		return
	}
	r.cleanupTask(context.Background(), env.Config, session)
}

// Closes the deleted profile's browsers and forgets the values its fills wrote
func (r *registrant) Delete(name string) error {
	if r.config.Exists(name) {
		r.cleanupProfile(context.Background(), r.config.In(name))
	}
	r.live.set(name, "", "")
	redact.Forget(name)
	return nil
}

// Closes a profile's browsers before its folder moves to a new name
func (r *registrant) Stop(name string) error {
	if r.config.Exists(name) {
		r.cleanupProfile(context.Background(), r.config.In(name))
	}
	r.live.set(name, "", "")
	return nil
}

// Keeps scrubbing the values the vault filled for a renamed profile under its new name
func (r *registrant) Move(old, renamed string) ([]string, error) {
	redact.Rename(old, renamed)
	return nil, nil
}

// Closes every browser this process started and reaps what crashed runs left, as icebath stops
func (r *registrant) Close() error {
	r.emergency(context.Background())
	return nil
}

// Endpoint the profile drives over DevTools, empty when none is attached
func (b *Browser) Endpoint(cfg *config.Config) string { return b.r.overrideRaw(cfg) }

// Endpoint the profile drives over DevTools as a user is shown it, empty when none is attached: the one attached as it was given, otherwise
// browser.cdp_url as the settings write it, every ${NAME} kept rather than the value of the variable it names
func (b *Browser) Shown(cfg *config.Config) string { return b.r.shownRaw(cfg) }

// Attaches the profile's browser tools to the endpoint, an empty one detaching them. The profile's browsers closed on each side of the
// change. Shown is the endpoint as a user is shown it, the endpoint itself for none
func (b *Browser) Attach(ctx context.Context, cfg *config.Config, endpoint, shown string) {
	b.r.cleanupProfile(ctx, cfg)
	b.r.live.set(cfg.Profile(), strings.TrimSpace(endpoint), strings.TrimSpace(shown))
	b.r.cleanupProfile(ctx, cfg)
}

// Ends the browser holding the user's own profile, that of the browser named or else of the default one
func (b *Browser) CloseProfile(cfg *config.Config, name string) (bool, string) {
	return CloseProfile(cfg, name)
}

// What the browser tools that drive your own browser lack to run
func unattached(*tools.Env) string { return "It needs your own browser connected." }

// The group of the browser tools, whose options are the area of the browser
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Browser", Area: browserconfig.Key, Order: 40}}
}
