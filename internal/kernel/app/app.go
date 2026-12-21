package kernelapp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	appapp "github.com/nickheyer/icebath/v2/internal/app/app"
	appdoctor "github.com/nickheyer/icebath/v2/internal/app/doctor"
	"github.com/nickheyer/icebath/v2/internal/app/printed"
	appslash "github.com/nickheyer/icebath/v2/internal/app/slash"
	appstatus "github.com/nickheyer/icebath/v2/internal/app/status"
	"github.com/nickheyer/icebath/v2/internal/app/tips"
	approvalsapp "github.com/nickheyer/icebath/v2/internal/approvals/app"
	backupapp "github.com/nickheyer/icebath/v2/internal/backup/app"
	botdesktopapp "github.com/nickheyer/icebath/v2/internal/botdesktop/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	debugapp "github.com/nickheyer/icebath/v2/internal/debug/app"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	doctorapp "github.com/nickheyer/icebath/v2/internal/doctor/app"
	extensionsapp "github.com/nickheyer/icebath/v2/internal/extensions/app"
	accessapp "github.com/nickheyer/icebath/v2/internal/gateway/access/app"
	gatewayapp "github.com/nickheyer/icebath/v2/internal/gateway/app"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	languagesapp "github.com/nickheyer/icebath/v2/internal/languages/app"
	logsapp "github.com/nickheyer/icebath/v2/internal/logs/app"
	memoryapp "github.com/nickheyer/icebath/v2/internal/memory/app"
	migrateapp "github.com/nickheyer/icebath/v2/internal/migrate/app"
	monitoringapp "github.com/nickheyer/icebath/v2/internal/monitoring/app"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	pauseapp "github.com/nickheyer/icebath/v2/internal/pause/app"
	peersapp "github.com/nickheyer/icebath/v2/internal/peers/app"
	pluginsapp "github.com/nickheyer/icebath/v2/internal/plugins/app"
	agentslash "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	defaultsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/app"
	profileapp "github.com/nickheyer/icebath/v2/internal/profile/app"
	promptapp "github.com/nickheyer/icebath/v2/internal/prompt/app"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	runnerapp "github.com/nickheyer/icebath/v2/internal/runner/app"
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
	securityapp "github.com/nickheyer/icebath/v2/internal/security/app"
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	sessionsbrowse "github.com/nickheyer/icebath/v2/internal/sessions/app/browse"
	setupapp "github.com/nickheyer/icebath/v2/internal/setup/app"
	shellpathapp "github.com/nickheyer/icebath/v2/internal/shellpath/app"
	stateapp "github.com/nickheyer/icebath/v2/internal/state/app"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusapp "github.com/nickheyer/icebath/v2/internal/status/app"
	terminalapp "github.com/nickheyer/icebath/v2/internal/terminal/app"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	trajectoriesapp "github.com/nickheyer/icebath/v2/internal/trajectories/app"
	uninstallapp "github.com/nickheyer/icebath/v2/internal/uninstall/app"
	updateapp "github.com/nickheyer/icebath/v2/internal/update/app"
	vaultapp "github.com/nickheyer/icebath/v2/internal/vault/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	uilang "github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Frontend adapts the terminal app to harness.Frontend.
type Frontend struct {
	markdown *printed.Markdown
	// mu protects app, cfg, window-local doctor and status runners, seated handles, and the last server, profile, and fallback state
	// sent to the app so updates apply only changed fields.
	mu               sync.Mutex
	app              *app.App
	cfg              *config.Config
	dr               *doctor.Doctor
	su               *status.Status
	state            stateapp.ConnectionState
	local            *connect.Client
	joined, attached bool
	profile, server  string
	fell             string
	answers          bool
}

// New constructs the terminal app frontend. kernel.Start calls Attach to wire plugin and local config facets onto a composed headless program.
func New() *Frontend {
	return &Frontend{
		markdown: printed.New(),
		dr:       newWindowDoctor(),
		su:       newWindowStatus(),
	}
}

func newWindowDoctor() *doctor.Doctor {
	dr := &doctor.Doctor{}
	appdoctor.Register(dr)
	return dr
}

func newWindowStatus() *status.Status {
	su := &status.Status{}
	appstatus.Register(su)
	return su
}

func (f *Frontend) doctor() *doctor.Doctor {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dr == nil {
		f.dr = newWindowDoctor()
	}
	return f.dr
}

func (f *Frontend) status() *status.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.su == nil {
		f.su = newWindowStatus()
	}
	return f.su
}

func (f *Frontend) currentApp() *app.App {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.app
}

// ClientInfo declares this frontend as the built-in icebath terminal app and lists the request kinds it handles.
func (f *Frontend) ClientInfo() harness.ClientInfo {
	return harness.ClientInfo{
		Name: "icebath",
		Kind: "tui",
		HandledRequests: []string{
			harness.RequestApproval,
			harness.RequestClarify,
			harness.RequestSecret,
			harness.RequestSudo,
		},
		// The server offers a client action and a message box tip only to a client that declared it, and this app has them all.
		ClientFeatures: slices.Concat(appslash.ClientFeatures(), agentslash.ClientFeatures(),
			[]string{tips.ShellLines, tips.Mentions, tips.ImagePaste}),
	}
}

// Attach registers plugin and core terminal app screens and wires local config paths before Start runs.
func (f *Frontend) Attach(prog *kernel.Program) {
	a := app.New()
	f.markdown = printed.New()
	cn, tv, pg, ss := providerapp.New(), toolsapp.New(), packagesapp.New(), secretsapp.New()

	var cfg *config.Config
	if prog != nil && prog.Config != nil {
		cfg = prog.Config
		a.SetLocalDirs(cfg.Dir(), cfg.ProfileDir, cfg.Profile)
	}
	if prog != nil && prog.Registries != nil {
		registries := pluginsapp.New(prog.Registries, a, cn, tv, ss, pg)
		defaultsapp.Register(registries)
	}

	registerAppScreens(a, f.localClient, f.connectionState, cn, pg, ss, tv)

	f.mu.Lock()
	f.app = a
	f.cfg = cfg
	f.state, f.local = nil, nil
	f.joined, f.attached, f.profile, f.server, f.fell, f.answers = false, false, "", "", "", false
	f.mu.Unlock()
}

// registerAppScreens registers the terminal app's screens without mutating server-side doctor, status, or languages registries.
func registerAppScreens(
	a *app.App,
	localClient func() *connect.Client,
	connectionState func() stateapp.ConnectionState,
	cn *providerapp.Connectors,
	pg *packagesapp.Programs,
	ss *secretsapp.Stores,
	tv *toolsapp.Views,
) {
	pauseapp.Register(a)
	setupapp.Register(a)
	trajectoriesapp.Register(a)
	languagesapp.Register(a)
	monitoringapp.Register(a)
	doctorapp.Register(a)
	securityapp.Register(a)
	statusapp.Register(a)
	logsapp.Register(a)
	debugapp.Register(a)
	uninstallapp.Register(a)
	updateapp.Register(a, localClient)
	shellpathapp.Register(a)
	migrateapp.Register(a)
	memoryapp.Register(a)
	runnerapp.Register(a)
	accessapp.Register(a)
	gatewayapp.Register(a)
	peersapp.Register(a)
	backupapp.Register(a)
	stateapp.Register(a, connectionState)
	profileapp.Register(a)
	appapp.Register(a)
	configapp.Register(a)
	providerapp.Register(a, cn)
	toolsapp.Register(a)
	promptapp.Register(a)
	terminalapp.Register(a)
	approvalsapp.Register(a)
	sessionsapp.Register(a)
	packagesapp.Register(a, pg)
	secretsapp.Register(a, ss)
	vaultapp.Register(a)
	botdesktopapp.Register(a)
	extensionsapp.Register(a, tv)
}

func (f *Frontend) localClient() *connect.Client {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.local
}

func (f *Frontend) connectionState() stateapp.ConnectionState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// profileConfig resolves the local profile config for window-side doctor checks and status sections.
func (f *Frontend) profileConfig(name string) (*config.Config, error) {
	f.mu.Lock()
	cfg := f.cfg
	f.mu.Unlock()
	if cfg == nil {
		return nil, errors.New("the terminal app is not attached to a settings folder")
	}
	if name == "" {
		name = cfg.Profile()
	}
	if !cfg.Exists(name) {
		return nil, fmt.Errorf("profile %s does not exist in this window's settings folder (%s), so terminal information "+
			"cannot be read for it", name, fsx.Tilde(cfg.Dir()))
	}
	return cfg.In(name), nil
}

// DoctorChecks plans and runs the terminal app's own checks for a DoctorWindowService ask.
func (f *Frontend) DoctorChecks(ctx context.Context, req *doctorv1.RunRequest, planOnly bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error) {
	cfg, err := f.profileConfig(req.GetProfile())
	if err != nil {
		return nil, nil, err
	}
	return f.doctor().WindowChecks(ctx, cfg, req, planOnly)
}

// StatusSections builds the terminal app's own status sections for a StatusWindowService ask.
func (f *Frontend) StatusSections(ctx context.Context, req *statusv1.ReportRequest) (*statusv1.AnswerRequest, error) {
	cfg, err := f.profileConfig(req.GetProfile())
	if err != nil {
		return nil, err
	}
	return f.status().WindowSections(ctx, cfg, req), nil
}

// Locales returns the translation catalogs the terminal app carries for its own words.
func (f *Frontend) Locales() fs.FS {
	return languagesapp.Locales()
}

// Markdown returns themed markdown rendering for CLI output.
func (f *Frontend) Markdown(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string {
	return f.markdown.Styled(ctx, conn, profile)
}

// PickSession runs the interactive full-screen session picker for CLI browse.
func (f *Frontend) PickSession(
	ctx context.Context, attended bool, sessions []*sessionsv1.Session, remove func(session *sessionsv1.Session) error,
) (string, bool) {
	return sessionsbrowse.Picker{}.PickSession(ctx, attended, sessions, remove)
}

// Run executes the terminal app until exit, converting app.Reconnect into *harness.Rejoin.
func (f *Frontend) Run(ctx context.Context, conn *connect.Client) error {
	err := f.currentApp().Run(ctx, conn)
	if again, ok := errors.AsType[*app.Reconnect](err); ok {
		return &harness.Rejoin{Profile: again.Profile}
	}
	return err
}

// hostConnectionState adapts harness.Host and an optional harness.LocalHost into stateapp.ConnectionState.
type hostConnectionState struct {
	host  harness.Host
	local harness.LocalHost
}

func (h *hostConnectionState) Profile() string {
	if h == nil || h.host == nil {
		return ""
	}
	return cmp.Or(h.host.Reach().Profile, h.host.Profile())
}

func (h *hostConnectionState) Running() string {
	if h == nil || h.host == nil {
		return ""
	}
	return h.host.Reach().Server
}

func (h *hostConnectionState) Local() bool {
	if h == nil || h.host == nil {
		return false
	}
	return h.host.Reach().Local
}

// Unreached says why the window uses the local server instead of its profile's server: that server did not answer, or work under
// way on the local server held the move.
func (h *hostConnectionState) Unreached() string {
	if h == nil || h.host == nil {
		return ""
	}
	reach := h.host.Reach()
	switch {
	case reach.Fell == "":
		return ""
	case reach.Why != "":
		return reach.Why
	}
	return "The server at " + reach.Fell + " could not be reached."
}

func (h *hostConnectionState) LocalBackend() bool {
	return h != nil && h.local != nil
}

func (h *hostConnectionState) Backend(profile string) (string, error) {
	if h == nil || h.local == nil {
		return "", nil
	}
	return h.local.Backend(profile)
}

func (h *hostConnectionState) SetBackend(profile, address string) error {
	if h == nil || h.local == nil {
		return errors.New("This window cannot change profile server settings.")
	}
	return h.local.SetBackend(profile, address)
}

func (h *hostConnectionState) CheckSwitch(ctx context.Context, profile, backend string) (*harness.SwitchBlock, error) {
	if h == nil || h.local == nil {
		return nil, nil
	}
	return h.local.CheckSwitch(ctx, profile, backend)
}

// Seat wires the harness Host handle and server-switch checks into the app.
func (f *Frontend) Seat(host harness.Host) {
	local, _ := harness.AsLocalHost(host)
	f.mu.Lock()
	a := f.app
	if host != nil {
		f.state = &hostConnectionState{host: host, local: local}
	} else {
		f.state = nil
	}
	if local != nil {
		f.local = local.LocalClient()
	} else {
		f.local = nil
	}
	f.mu.Unlock()
	if a != nil {
		a.Seat(host)
	}
}

// Consent shows the user one action a server on another machine wants to take on this computer and returns their answer.
func (f *Frontend) Consent(ctx context.Context, ask harness.DeviceConsent) harness.DeviceDecision {
	return f.currentApp().Consent(ctx, ask)
}

// Reached updates the app with server and profile connection changes, deduplicating unchanged server/profile pairs and handling fallback
// recovery.
func (f *Frontend) Reached(reach harness.Reach) {
	f.mu.Lock()
	a := f.app
	if a == nil {
		f.mu.Unlock()
		return
	}
	setServer := !f.joined || reach.Profile != f.profile || reach.Server != f.server || reach.Local != f.attached
	if setServer {
		f.joined, f.profile, f.server, f.attached = true, reach.Profile, reach.Server, reach.Local
	}
	if reach.Fell != "" && reach.Fell == f.fell && reach.Answers && !f.answers {
		f.answers = true
		f.mu.Unlock()
		if setServer {
			a.Server(reach)
		}
		a.Answers()
		return
	}
	f.fell, f.answers = reach.Fell, reach.Answers
	f.mu.Unlock()

	if setServer {
		a.Server(reach)
	}
	var move func(shown []tui.Shown) error
	if reach.Move != nil {
		move = func(shown []tui.Shown) error {
			open := make([]harness.Open, 0, len(shown))
			for _, session := range shown {
				open = append(open, harness.Open{Profile: session.Profile, ID: session.ID})
			}
			return reach.Move(open)
		}
	}
	a.FellBack(reach.Fell, move)
	if reach.Answers {
		a.Answers()
	}
}

// Say displays a line in the app immediately or on startup.
func (f *Frontend) Say(text string) {
	f.currentApp().Say(text)
}

// Shed instructs the app's cards to drop cached rendered output.
func (f *Frontend) Shed(all bool) {
	f.currentApp().Shed(all)
}

// Move triggers an app layout save and reconnect for profile.
func (f *Frontend) Move(profile string) {
	f.currentApp().Reconnect(profile)
}

// Speak sets the UI toolkit language.
func (f *Frontend) Speak(language *lang.Language) {
	uilang.Use(language)
}
