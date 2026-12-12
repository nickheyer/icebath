package kernel

import (
	"context"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/install"
	installuninstall "github.com/nickheyer/icebath/v2/internal/install/uninstall"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/network"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
	"github.com/nickheyer/icebath/v2/internal/proxy"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretscli "github.com/nickheyer/icebath/v2/internal/secrets/cli"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/state"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/internal/update"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
)

// RunOptions captures resolved startup flags and profile selection for a process run.
type RunOptions struct {
	Args     []string
	Dir      string
	Serving  bool
	Boot     profile.Boot
	Picked   string
	PickedBy string
	Yolo     bool
}

// Module registers optional or plugin features with the headless registries and may also expose frontend facets.
type Module interface {
	ID() string
	Register(*plugins.Registries) error
}

// Program stores constructed core hosts and headless registries for a process run.
type Program struct {
	ctx        context.Context
	end        context.CancelFunc
	Config     *config.Config
	Server     *server.Server
	Registries *plugins.Registries

	stopFn func() error
	self   *running.Self
	mods   []Module

	// front is the attached frontend, or nil when running headless.
	front Frontend
	// computer offers this machine to the agent of a server on another machine when the user allows it.
	computer *computer
	// router routes warnings to server notices, the frontend, or stderr.
	router *WarningRouter
	// window tracks client requests for a terminal or CLI run.
	window *client.Window
	// reachMu protects the current frontend connection state.
	reachMu sync.Mutex
	reach   Reach
	// runMu guards ending, which cancels the active frontend run.
	runMu  sync.Mutex
	ending context.CancelCauseFunc

	storing atomic.Bool
	// attached is set while the terminal uses the server of this settings folder on this machine rather than its built-in server
	attached atomic.Bool
	// share is the window's place among the terminals of its settings folder: the host it publishes or follows (host.go).
	share  sharing
	others installuninstall.Others
	// daemon is the background service of this settings folder, which also stops and replaces the folder's server on request.
	daemon      *install.Daemon
	launchGiven launch.Given
	joinFn      func(ctx context.Context, profile string, again bool) (*connect.Client, string, error)
	joinedMsg   string

	// spills garbage-collects tool output files left by deleted sessions.
	spills tools.Collector

	// exitCode is the status a serving process ends with once it stops, zero for an ordinary stop (exitWith).
	exitCode atomic.Int32
	// ordered settles once what a termination signal means under the service manager (stopOrdered), before the chat apps are told
	ordered sync.Once
	// reporter is the status reporter told goodbye before the idle watcher suspends this machine.
	reporter gateway.Goodbyer

	nw  *network.Network
	lg  *logs.Logs
	di  *diagnostics.Diagnostics
	pr  *profile.Profiles
	st  *state.State
	c   *cli.CLI
	p   *provider.Provider
	si  *providercli.SignIns
	t   *transport.Transport
	cr  *credentials.Credentials
	m   *models.Models
	hk  *hooks.Hooks
	tl  *tools.Tools
	s   *sessions.Sessions
	sl  *slash.Slash
	pm  *prompt.Prompt
	w   *web.Web
	ax  *auxiliary.Auxiliary
	ap  *approvals.Approvals
	tm  *terminal.Terminal
	pk  *packages.Packages
	sk  *skills.Skills
	mc  *mcp.MCP
	cx  *contexts.Contexts
	ln  *launch.Launch
	wt  *worktrees.Worktrees
	pj  *projects.Projects
	sc  *secrets.Secrets
	scc *secretscli.Commands
	ssc *sessionscli.Commands
	va  *vault.Vault
	br  *browser.Browser
	bd  *botdesktop.Desktop
	dl  *delegation.Delegation
	gn  *generation.Generation
	sp  *speech.Speech
	rn  *runner.Runner
	ga  *access.Access
	gw  *gateway.Gateway
	ah  *api.API
	eh  *acp.ACP
	ex  *extensions.Extensions
	mh  *memory.Memory
	pe  *peers.Peers
	dr  *doctor.Doctor
	su  *status.Status
	au  *security.Security
	bk  *backup.Backup
	un  *uninstall.Uninstall
	up  *update.Updater
	sh  *shellpath.ShellPath
	mg  *migrate.Migrate
	dg  *debug.Debug
	lh  *languages.Languages
	mo  *monitoring.Monitoring
	tk  *tokenizers.Tokenizers
	tj  *trajectories.Trajectories
	rf  *references.References
	ps  *pause.Pause
	gr  *msgraph.Graph
	rd  *redact.Redaction
	fr  *setup.Setup
	px  *proxy.Proxy
}

// Stop releases every constructed host in shutdown order.
func (p *Program) Stop() error {
	return p.stopFn()
}

// State returns the server state host for frontend server settings.
func (p *Program) State() *state.State {
	return p.st
}

// CLI returns the CLI host so frontends can configure output rendering.
func (p *Program) CLI() *cli.CLI {
	return p.c
}

// SessionCommands returns session CLI commands so frontends can attach an interactive picker.
func (p *Program) SessionCommands() *sessionscli.Commands {
	return p.ssc
}

// Modules returns the registered kernel modules.
func (p *Program) Modules() []Module {
	return p.mods
}
