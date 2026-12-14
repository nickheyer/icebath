package kernelapp

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	appapp "github.com/nickheyer/icebath/v2/internal/app/app"
	appdoctor "github.com/nickheyer/icebath/v2/internal/app/doctor"
	"github.com/nickheyer/icebath/v2/internal/app/printed"
	appstatus "github.com/nickheyer/icebath/v2/internal/app/status"
	approvalsapp "github.com/nickheyer/icebath/v2/internal/approvals/app"
	backupapp "github.com/nickheyer/icebath/v2/internal/backup/app"
	botdesktopapp "github.com/nickheyer/icebath/v2/internal/botdesktop/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	debugapp "github.com/nickheyer/icebath/v2/internal/debug/app"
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
	statusapp "github.com/nickheyer/icebath/v2/internal/status/app"
	terminalapp "github.com/nickheyer/icebath/v2/internal/terminal/app"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	trajectoriesapp "github.com/nickheyer/icebath/v2/internal/trajectories/app"
	uninstallapp "github.com/nickheyer/icebath/v2/internal/uninstall/app"
	updateapp "github.com/nickheyer/icebath/v2/internal/update/app"
	vaultapp "github.com/nickheyer/icebath/v2/internal/vault/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	uilang "github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Module is a kernel module that also provides terminal app facets. New finds it via type assertion after built-in plugins register.
type Module interface {
	RegisterApp(registries *pluginsapp.Registries) error
}

// Frontend adapts the terminal app to harness.Frontend.
type Frontend struct {
	resumeToken string
	markdown    *printed.Markdown
	// mu protects app, the seated handles, and the last server, profile, and fallback state sent to the app so updates apply only changed fields.
	mu              sync.Mutex
	app             *app.App
	state           harness.ConnectionState
	local           *connect.Client
	joined          bool
	profile, server string
	fell            string
	answers         bool
}

// New constructs the terminal app frontend. Call Attach (invoked automatically by the harness before Start) to register facets onto a
// composed headless program.
func New() *Frontend {
	a := app.New()
	return &Frontend{resumeToken: a.ResumeToken(), app: a, markdown: printed.New()}
}

func (f *Frontend) currentApp() *app.App {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.app
}

// ClientInfo declares this frontend as the built-in icebath TUI.
func (f *Frontend) ClientInfo() harness.ClientInfo {
	return harness.ClientInfo{Name: "icebath", Kind: "tui"}
}

// Attach registers plugin, module, and core terminal app facets onto prog before Start runs.
func (f *Frontend) Attach(prog *kernel.Program) {
	a := app.NewWithResumeToken(f.resumeToken)
	if f.resumeToken == "" {
		f.resumeToken = a.ResumeToken()
	}
	cn, tv, pg, ss := providerapp.New(), toolsapp.New(), packagesapp.New(), secretsapp.New()

	registries := pluginsapp.New(prog.Registries, a, cn, tv, ss, pg)
	defaultsapp.Register(registries)
	for _, mod := range prog.Modules() {
		if with, ok := mod.(Module); ok {
			if err := with.RegisterApp(registries); err != nil {
				panic(err)
			}
		}
	}

	pauseapp.Register(a)
	setupapp.Register(a)
	trajectoriesapp.Register(a)
	languagesapp.Register(a, prog.Registries.Languages)
	monitoringapp.Register(a)
	doctorapp.Register(a)
	securityapp.Register(a)
	statusapp.Register(a)
	logsapp.Register(a)
	debugapp.Register(a)
	uninstallapp.Register(a)
	updateapp.Register(a, f.localClient)
	shellpathapp.Register(a)
	migrateapp.Register(a)
	memoryapp.Register(a)
	runnerapp.Register(a)
	accessapp.Register(a)
	gatewayapp.Register(a)
	peersapp.Register(a)
	backupapp.Register(a)
	stateapp.Register(a, f.connectionState)
	profileapp.Register(a)
	appapp.Register(a)
	appdoctor.Register(prog.Registries.Doctor.Host())
	appstatus.Register(prog.Registries.Status.Host())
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

	f.mu.Lock()
	f.app = a
	f.state, f.local = nil, nil
	f.joined, f.profile, f.server, f.fell, f.answers = false, "", "", "", false
	f.mu.Unlock()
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

// Markdown returns themed markdown rendering for CLI output.
func (f *Frontend) Markdown(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string {
	return f.markdown.Styled(ctx, conn, profile)
}

// PickSession runs the interactive full-screen session picker for CLI browse.
func (f *Frontend) PickSession(ctx context.Context, attended bool, sessions []*sessionsv1.Session, remove func(session *sessionsv1.Session) error) (string, bool) {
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

// Seat wires the harness Host handle and server-switch checks into the app.
func (f *Frontend) Seat(host *harness.Host) {
	f.mu.Lock()
	a := f.app
	f.state = host.State()
	f.local = host.Local()
	f.mu.Unlock()
	a.Seat(host)
}

// Consent shows the user one action a server on another machine wants to take on this computer and returns their answer.
func (f *Frontend) Consent(ctx context.Context, ask harness.DeviceConsent) harness.DeviceDecision {
	return f.currentApp().Consent(ctx, ask)
}

// Reached updates the app with server and profile connection changes, deduplicating unchanged server/profile pairs and handling fallback
// recovery.
func (f *Frontend) Reached(reach harness.Reach) {
	server := reach.Server
	if reach.Local {
		server = ""
	}
	f.mu.Lock()
	a := f.app
	setServer := !f.joined || reach.Profile != f.profile || server != f.server
	if setServer {
		f.joined, f.profile, f.server = true, reach.Profile, server
	}
	if reach.Fell != "" && reach.Fell == f.fell && reach.Answers && !f.answers {
		f.answers = true
		f.mu.Unlock()
		if setServer {
			a.Server(server, reach.Profile)
		}
		a.Answers()
		return
	}
	f.fell, f.answers = reach.Fell, reach.Answers
	f.mu.Unlock()

	if setServer {
		a.Server(server, reach.Profile)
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
