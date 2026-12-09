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

// Module is a kernel module that also brings facets for the terminal app. New finds it by type assertion among the program's modules, and
// calls it after the built-in plugins registered their facets.
type Module interface {
	RegisterApp(registries *pluginsapp.Registries) error
}

// Frontend is the terminal app behind the kernel's Frontend contract. It passes the kernel's calls to the app and returns the app's
// answers in kernel types.
type Frontend struct {
	app *app.App
	// The server, profile and fallback address last passed to the app, so a later state changes only its new part. Guarded by mu
	mu              sync.Mutex
	joined          bool
	profile, server string
	fell            string
	answers         bool
}

// New builds the terminal app over a headless program and registers every terminal app facet: the plugin facets first, in the order
// the headless plugin registration uses, then the facets modules bring, then the core facets. It also gives the command line host the
// app's markdown drawing and gives the session commands the app's picker.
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

	// Commands draw markdown in the profile's app style
	prog.CLI().Draw(printed.New())
	// The sessions browse command opens the app's full screen picker
	prog.SessionCommands().Picking(sessionsbrowse.Picker{})
	return &Frontend{app: a}
}

// Run runs the app's screens on the connection until the user quits. A run that ends for a move to another profile's server returns a
// *kernel.Rejoin.
func (f *Frontend) Run(ctx context.Context, conn *connect.Client) error {
	err := f.app.Run(ctx, conn)
	if again, ok := errors.AsType[*app.Reconnect](err); ok {
		return &kernel.Rejoin{Profile: again.Profile}
	}
	return err
}

// Seat gives the app its window and the kernel's answers about moving to another server.
func (f *Frontend) Seat(terminal *kernel.Terminal) {
	f.app.Window(terminal.Window())
	f.app.Refusing(terminal.Refuses)
	f.app.Connecting(terminal.Connects)
}

// Reached tells the app where its connection goes. The app hears about the server only when the server or the profile changed,
// because the app reads both while it runs and they change only between runs. A state that differs only in its answer marks the fallback
// as answering and keeps the app's move function.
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

// Say shows a line in the app at once, or when the app opens.
func (f *Frontend) Say(text string) {
	f.app.Say(text)
}

// Shed makes the app's cards drop cached drawings.
func (f *Frontend) Shed(all bool) {
	f.app.Shed(all)
}

// Move ends the running app after it saved its layout, so the kernel connects again for the profile.
func (f *Frontend) Move(profile string) {
	f.app.Reconnect(profile)
}

// Speak makes the kit draw its own texts in the language.
func (f *Frontend) Speak(language *lang.Language) {
	uilang.Use(language)
}
