// Package tools implements the browser plugin tools: browser_exec, browser_cdp, browser_dialog, and browser_vault.
package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	sessionstore "github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/vault"
)

// Tool names registered by the browser plugin.
const (
	Exec   = "browser_exec"
	CDP    = "browser_cdp"
	Dialog = "browser_dialog"
	Vault  = "browser_vault"
)

type registrant struct {
	registry  *tools.Registry
	approvals *approvals.Approvals
	config    *config.Config
	browser   *browser.Browser
	desktop   *botdesktop.Desktop
	terminal  *terminal.Terminal
	vault     *vault.Vault
	packages  *packages.Packages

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

// capturer lets trusted in-process plugins pin a task's running CDP supervisor through the browser host. It declares no providers or
// pages of its own.
type capturer struct {
	browser.Declared
	r *registrant
}

func (c capturer) Capture(task string) (*browser.Captured, error) {
	return c.r.supervisors.capture(task)
}

// Browser exposes the browser plugin host interface the browser service and /browser run.
type Browser struct{ r *registrant }

func Register(registry *tools.Registry, stores *sessionstore.Registry, profiles *profile.Registry, cfg *config.Config, host *browser.Browser,
	desktop *botdesktop.Desktop, term *terminal.Terminal, safe *vault.Vault, pm *packages.Packages) *Browser {
	r := &registrant{registry: registry, config: cfg, browser: host, desktop: desktop, terminal: term, vault: safe, packages: pm,
		live: liveOverrides{}, launcher: newLauncher(), lightpanda: lightpandas{servers: map[string]*lightpandaServer{}, probed: map[string]bool{}},
		sessions: newSessions(), sandbox: newSandboxes(), supervisors: newSupervisors(), execs: newExecSessions(), exec: newExecState()}
	registry.Register(r)
	profiles.Register(r)
	host.Register(capturer{r: r})
	stores.OnRelease(func(ctx context.Context, session string) { r.cleanupTask(ctx, r.config, session) })
	b := &Browser{r: r}
	cfg.Guard(browserconfig.CDPURL, b.guard())
	return b
}

// WithApprovals attaches the command/script approval host for browser_exec checks.
func (b *Browser) WithApprovals(a *approvals.Approvals) {
	b.r.approvals = a
}

func (r *registrant) hostExecBlocked(cfg *config.Config) string {
	if tools.HostedProfile(cfg) {
		return "browser_exec runs host Python and is unavailable for a hosted profile."
	}
	if r.terminal == nil {
		return ""
	}
	backend, err := r.terminal.Configured(cfg)
	if err != nil {
		return fmt.Sprintf("browser_exec refused: %s", err)
	}
	if _, hosted := terminal.Hosted(cfg); hosted || backend.Remote || backend.Container || r.terminal.Sandboxed(cfg) {
		return "browser_exec runs host Python and is unavailable when terminal commands run inside a container or remote sandbox."
	}
	return ""
}

// guard synchronizes writes to browser.cdp_url with the live endpoint override while preserving ${NAME} syntax.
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
			Fit:     fitExec,
			// Advertised only when the user's own browser profile is on offer.
			Accepts: []string{"local"},
			Handler: r.execute,
			Returns: execReturns(),
			Check:   func(env *tools.Env) bool { return r.hostExecBlocked(env.Config) == "" },
			Lacks:   func(env *tools.Env) string { return r.hostExecBlocked(env.Config) },
			// Scripts mutate page state and may fail or time out during normal use.
			Effect:    tools.Mutates,
			Fallible:  true,
			Untrusted: true,
			// Enforced via timeout_s up to execMax.
			Timeout: -1,
			Search:  tools.Listed,
			Live:    true,
			// Executes Python locally via the code runner; unavailable without terminal access.
			Runs: tools.RunsCode,
			// A script can change any file, so the session's project is snapshotted and its changes attributed to the call.
			Shell: script,
			// The handler asks for approval to run a script on this computer, so it reports when the script starts.
			Starts: true,
			// Keep leading lines when truncating long script output.
			Preview: tools.Preview{Long: true},
		},
		{
			Name:      CDP,
			Toolset:   "browser-cdp",
			Title:     "Browser command",
			About:     "Send low-level commands to a connected browser",
			Group:     "Browser",
			Icon:      tools.IconFetch,
			Subject:   "method",
			Shown:     shownCDP,
			Schema:    cdpSchema(),
			Fit:       fitCDP,
			Handler:   r.cdp,
			Returns:   cdpReturns(),
			Check:     attached,
			Lacks:     unattached,
			Untrusted: true,
			Search:    tools.Listed,
			Live:      true,
		},
		{
			Name:        Dialog,
			Toolset:     "browser-cdp",
			Title:       "Page pop-up",
			About:       "Answer a pop-up blocking a page in a connected browser",
			Group:       "Browser",
			Icon:        tools.IconAsk,
			Subject:     "action",
			Interactive: true,
			Schema:      dialogSchema(),
			Handler:     r.dialog,
			Returns:     dialogReturns(),
			Check:       attached,
			Lacks:       unattached,
			Effect:      tools.Mutates,
			Untrusted:   true,
			Search:      tools.Listed,
			Live:        true,
		},
		{
			Name:    Vault,
			Toolset: "browser",
			Title:   "Autofill",
			About:   "Fill saved accounts, codes, and cards into a web page",
			Group:   "Browser",
			Icon:    tools.IconWrite,
			Subject: "action",
			Schema:  r.vaultSchema(nil),
			Dynamic: r.vaultSchema,
			Fit:     fitVault,
			Handler: r.vaultTool,
			Returns: vaultReturns(),
			Effect:  tools.Mutates,
			Search:  tools.Rare,
			Live:    true,
			// A card fill waits for the user to confirm it, so the handler reports when each action starts.
			Starts: true,
		},
	}
}

// execReturns is the shape of a browser_exec result, in the order exec.go writes it.
func execReturns() map[string]any {
	return tools.Returned("", []string{"success"}, map[string]any{
		"success":                  tools.Property("boolean", "True when the script ran to its end."),
		"exit_code":                tools.Property("integer", "Exit code of the script."),
		"output":                   tools.Property("string", "What the script printed, with secrets masked."),
		"workspace":                tools.Property("string", "Folder the script ran in, whose files stay between calls."),
		"session":                  tools.Property("string", "Browser session the script used."),
		"real_profile_unavailable": tools.Property("string", "Why the person's own browser profile could not be used."),
		"stderr":                   tools.Property("string", "What the script wrote to its error stream."),
		"screenshot_path":          tools.SavedFile("Screenshot the script took."),
		"native_vision":            tools.Property("boolean", "True when the screenshot is attached for the model to look at."),
		"error":                    tools.Property("string", "Why the script did not run."),
		"code":                     tools.Property("string", "Code of a refusal, such as human_has_control."),
	})
}

// cdpReturns is the shape of a browser_cdp result: the Chrome DevTools method called and what it answered.
func cdpReturns() map[string]any {
	return tools.Returned("", []string{"success"}, map[string]any{
		"success":    tools.Property("boolean", "True when the browser answered."),
		"method":     tools.Property("string", "DevTools method called."),
		"result":     map[string]any{"description": "The browser's answer as it sent it, with secrets and binary data masked."},
		"target_id":  tools.Property("string", "Target the method was sent to."),
		"frame_id":   tools.Property("string", "Frame the method was sent to."),
		"session_id": tools.Property("string", "DevTools session the method was sent in."),
		"error":      tools.Property("string", "Why the method was not called or failed."),
		"cdp_docs":   tools.Property("string", "Where the DevTools methods are documented."),
		"code":       tools.Property("string", "Code of a refusal, such as human_has_control."),
	})
}

// dialogReturns is the shape of a browser_dialog result: the dialog the page showed and what was done with it.
func dialogReturns() map[string]any {
	return tools.Returned("", []string{"success"}, map[string]any{
		"success": tools.Property("boolean", "True when the dialog was handled."),
		"action":  tools.Property("string", "What was done with the dialog: accept or dismiss."),
		"dialog":  map[string]any{"type": "object", "description": "The dialog the page showed."},
		"error":   tools.Property("string", "Why it was not handled."),
		"code":    tools.Property("string", "Code of a refusal, such as human_has_control."),
	})
}

// vaultReturns is the shape of a browser_vault result: the saved logins, cards and addresses as handles and the password managers that
// are locked, what unlocking, saving a login, entering a code or filling did, or why it was refused. No secret is ever in it.
func vaultReturns() map[string]any {
	texts := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	item := tools.Returned("", []string{"handle", "backend", "label", "kind", "origin", "available"}, map[string]any{
		"handle":          tools.Property("string", "Handle the fill action takes."),
		"backend":         tools.Property("string", "Password manager the item is in."),
		"label":           tools.Property("string", "Name of the item."),
		"kind":            tools.Property("string", "Login, card or address."),
		"origin":          map[string]any{"type": []any{"string", "null"}, "description": "Site the item is for."},
		"available":       tools.Property("boolean", "True when the item can be filled."),
		"allowed_origins": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Sites it may fill."},
		"two_factor":      tools.Property("string", "How a second factor is given."),
		"identifier":      tools.Property("string", "Login identifier, never the password."),
		"identifier_type": tools.Property("string", "Kind of identifier."),
	})
	manager := func(last, description string) map[string]any {
		return tools.Returned("", []string{"backend", "display_name", last}, map[string]any{
			"backend":      tools.Property("string", "Password manager."),
			"display_name": tools.Property("string", "Name of the password manager."),
			last:           tools.Property("string", description),
		})
	}
	return tools.Returned("", []string{"success"}, map[string]any{
		"success":           tools.Property("boolean", "True when the action was done."),
		"error_type":        tools.Property("string", "Kind of failure, such as origin_mismatch or unlock_cancelled."),
		"error":             tools.Property("string", "Why the action was not done."),
		"code":              tools.Property("string", "Code of a refusal, such as human_has_control."),
		"handle":            tools.Property("string", "Handle of the login saved."),
		"backend":           tools.Property("string", "Password manager acted on."),
		"display_name":      tools.Property("string", "Name of the password manager."),
		"already_unlocked":  tools.Property("boolean", "True when the password manager was unlocked already."),
		"kind":              tools.Property("string", "Kind of item filled."),
		"items":             map[string]any{"type": "array", "items": item, "description": "Items that can be filled, for the list action."},
		"locked":            map[string]any{"type": "array", "items": manager("unlock", "How to unlock it."), "description": "Password managers that are locked."},
		"errors":            map[string]any{"type": "array", "items": manager("error", "Why its items could not be listed."), "description": "Password managers whose items could not be listed."},
		"hint":              tools.Property("string", "What to do when nothing is saved."),
		"filled_fields":     tools.Property("integer", "Number of fields filled."),
		"origin":            tools.Property("string", "Site the page is on."),
		"identifier":        tools.Property("string", "Login identifier saved, never the password."),
		"identifier_type":   tools.Property("string", "Kind of identifier."),
		"identifier_filled": tools.Property("boolean", "True when the login identifier was filled as well as the password."),
		"fill":              map[string]any{"type": "object", "description": "What filling the saved login did, as the fill action answers."},
		"source":            tools.Property("string", "Where a one-time code came from: user, or the password manager."),
		"fields":            texts,
		"next":              tools.Property("string", "What to do next."),
	})
}

// SavedFolders names the folders of the profile browser_exec saves screenshots and script files in, which a result's screenshot_path
// names: the workspace every task's scripts run in and the helper's own scratch folder.
func (r *registrant) SavedFolders() []string {
	return []string{"cache/browser-use/workspace", "cache/browser-use/tmp"}
}

// Ended tears down task browsers at turn end unless browser.headed keeps the window visible.
func (r *registrant) Ended(env *tools.Env, session string) {
	if session == "" || headed(env.Config) {
		return
	}
	r.cleanupTask(context.Background(), env.Config, session)
}

// Delete closes browsers and clears vault redaction entries for a deleted profile.
func (r *registrant) Delete(name string) error {
	if r.config.Exists(name) {
		r.cleanupProfile(context.Background(), r.config.In(name))
	}
	r.live.set(name, "", "")
	redact.Forget(name)
	return nil
}

// Stop closes a profile's browsers before its directory is renamed.
func (r *registrant) Stop(name string) error {
	if r.config.Exists(name) {
		r.cleanupProfile(context.Background(), r.config.In(name))
	}
	r.live.set(name, "", "")
	return nil
}

// Move updates vault redaction tracking when a profile is renamed.
func (r *registrant) Move(old, renamed string) ([]string, error) {
	redact.Rename(old, renamed)
	return nil, nil
}

// Close stops all browsers launched by this process and reaps orphans on exit.
func (r *registrant) Close() error {
	r.emergency(context.Background())
	return nil
}

// Endpoint returns the active DevTools override URL, or "".
func (b *Browser) Endpoint(cfg *config.Config) string { return b.r.overrideRaw(cfg) }

// Shown returns the display form of the active DevTools override URL, preserving ${NAME} references.
func (b *Browser) Shown(cfg *config.Config) string { return b.r.shownRaw(cfg) }

// Attach binds the profile's browser tools to endpoint (or detaches if empty), closing active sessions around the change.
func (b *Browser) Attach(ctx context.Context, cfg *config.Config, endpoint, shown string) {
	b.r.cleanupProfile(ctx, cfg)
	b.r.live.set(cfg.Profile(), strings.TrimSpace(endpoint), strings.TrimSpace(shown))
	b.r.cleanupProfile(ctx, cfg)
}

// CloseProfile closes the browser holding the user's real profile.
func (b *Browser) CloseProfile(cfg *config.Config, name string) (bool, string) {
	return CloseProfile(cfg, name)
}

// unattached explains why connected browser tools cannot run without a connected browser.
func unattached(*tools.Env) string { return "Requires a connected browser." }

// Groups returns the settings group metadata for the Browser tools.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{
		Title: "Browser",
		Order: 40,
		Link: &tools.GroupLink{
			ConfigSection: browserconfig.Key,
			Label:         "Browser",
			Guidance:      "Change browser settings with /settings " + browserconfig.Key + ", and connect your own browser with /browser.",
			SlashCommand:  "settings " + browserconfig.Key,
		},
	}}
}
