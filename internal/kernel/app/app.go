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
	"github.com/nickheyer/icebath/v2/internal/client"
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
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	uilang "github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Module is a kernel module that also provides terminal app facets. New finds it via type assertion after built-in plugins register.
type Module interface {
	RegisterApp(registries *pluginsapp.Registries) error
}

// Frontend adapts the terminal app to kernel.Frontend.
type Frontend struct {
	app *app.App
	// mu protects the last server, profile, and fallback state sent to the app so updates apply only changed fields.
	mu              sync.Mutex
	joined          bool
	profile, server string
	fell            string
	answers         bool
}

// New constructs the terminal app around a headless program, registers plugin, module, and core facets, and attaches markdown rendering
// and the session picker.
func New(prog *kernel.Program) *Frontend {
	cfg, srv := prog.Config, prog.Server
	a := app.New(cfg)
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
	updateapp.Register(a, client.InProcess(srv.Services, nil))
	shellpathapp.Register(a)
	migrateapp.Register(a)
	memoryapp.Register(a)
	runnerapp.Register(a)
	accessapp.Register(a)
	gatewayapp.Register(a)
	peersapp.Register(a)
	backupapp.Register(a)
	stateapp.Register(a, prog.State())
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

	// Render CLI markdown output using the profile's app theme.
	prog.CLI().Draw(printed.New())
	// Attach the interactive full-screen session picker for CLI browse.
	prog.SessionCommands().Picking(sessionsbrowse.Picker{})
	return &Frontend{app: a}
}

// Run executes the terminal app until exit, converting app.Reconnect into *kernel.Rejoin.
func (f *Frontend) Run(ctx context.Context, conn *connect.Client) error {
	err := f.app.Run(ctx, conn)
	if again, ok := errors.AsType[*app.Reconnect](err); ok {
		return &kernel.Rejoin{Profile: again.Profile}
	}
	return err
}

// Seat wires the kernel's Terminal handle and server-switch checks into the app.
func (f *Frontend) Seat(terminal *kernel.Terminal) {
	f.app.Window(terminal.Window())
	f.app.Refusing(terminal.Refuses)
	f.app.Connecting(terminal.Connects)
	f.app.Offering(terminal)
}

// Consent shows the user one action a server on another machine wants to take on this computer and returns their answer.
func (f *Frontend) Consent(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
	return f.app.Consent(ctx, ask)
}

// Reached updates the app with server and profile connection changes, deduplicating unchanged server/profile pairs and handling fallback
// recovery.
func (f *Frontend) Reached(reach kernel.Reach) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.joined || reach.Profile != f.profile || reach.Server != f.server {
		f.app.Server(reach.Server, reach.Profile)
		f.joined, f.profile, f.server = true, reach.Profile, reach.Server
	}
	if reach.Fell != "" && reach.Fell == f.fell && reach.Answers && !f.answers {
		f.app.Answers()
		f.answers = true
		return
	}
	var move func(shown []tui.Shown) error
	if reach.Move != nil {
		move = func(shown []tui.Shown) error {
			open := make([]kernel.Open, 0, len(shown))
			for _, session := range shown {
				open = append(open, kernel.Open{Profile: session.Profile, ID: session.ID})
			}
			return reach.Move(open)
		}
	}
	f.app.FellBack(reach.Fell, move)
	f.fell, f.answers = reach.Fell, false
	if reach.Answers {
		f.app.Answers()
		f.answers = true
	}
}

// Say displays a line in the app immediately or on startup.
func (f *Frontend) Say(text string) {
	f.app.Say(text)
}

// Shed instructs the app's cards to drop cached rendered output.
func (f *Frontend) Shed(all bool) {
	f.app.Shed(all)
}

// Move triggers an app layout save and reconnect for profile.
func (f *Frontend) Move(profile string) {
	f.app.Reconnect(profile)
}

// Speak sets the UI toolkit language.
func (f *Frontend) Speak(language *lang.Language) {
	uilang.Use(language)
}
