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

// Module registers optional or plugin functionality against the assembled headless registries. A module that also brings facets for a
// frontend offers them through an ability that frontend defines and finds by type assertion.
type Module interface {
	ID() string
	Register(*plugins.Registries) error
}

// Program keeps every constructed core host and its headless registries before and during a run.
type Program struct {
	ctx        context.Context
	end        context.CancelFunc
	Config     *config.Config
	Server     *server.Server
	Registries *plugins.Registries

	stopFn func() error
	self   *running.Self
	mods   []Module

	// Frontend attached at Start, nil when the run has no frontend
	front Frontend
	// Routes warnings to the server's notices, the frontend or the command line, set at Start
	router *WarningRouter
	// Window for this terminal's requests, nil until a window or a command runs
	window *client.Window
	// Where the frontend's connection goes at the moment
	reachMu sync.Mutex
	reach   Reach
	// Ends the frontend's current run with a cause, nil between runs
	runMu  sync.Mutex
	ending context.CancelCauseFunc

	storing     atomic.Bool
	others      installuninstall.Others
	launchGiven launch.Given
	joinFn      func(ctx context.Context, profile string, again bool) (*connect.Client, string, error)
	joinedMsg   string

	// Collects in the background the saved tool results that removed sessions pointed at, one collection at a time
	spills tools.Collector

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
}

// Stop releases every constructed host in shutdown order.
func (p *Program) Stop() error {
	return p.stopFn()
}

// State returns the host that knows which server each profile's windows use, for a frontend's server screen.
func (p *Program) State() *state.State {
	return p.st
}

// CLI returns the command line host, so a frontend can give commands a way to draw.
func (p *Program) CLI() *cli.CLI {
	return p.c
}

// SessionCommands returns the session commands, so a frontend can give them its session picker.
func (p *Program) SessionCommands() *sessionscli.Commands {
	return p.ssc
}

// Modules returns the modules given to the composition, so a frontend can ask each module for frontend facets.
func (p *Program) Modules() []Module {
	return p.mods
}
