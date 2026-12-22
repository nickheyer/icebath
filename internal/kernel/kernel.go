package kernel

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/browser"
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
	"github.com/nickheyer/icebath/v2/internal/proxy"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/remote"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechvoice "github.com/nickheyer/icebath/v2/internal/speech/voice"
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

// Options names the settings folder a standalone server starts in and the profile it starts on.
type Options struct {
	// Dir is the settings folder.
	Dir string
	// Boot is what the process found out about the account it runs as before any profile loaded.
	Boot profile.Boot
	// Picked is the profile the server starts on, and PickedBy says what chose it. Both are empty when the settings folder decides.
	Picked   string
	PickedBy string
}

// Program stores the constructed core hosts and registries of one icebath server, standalone or embedded.
type Program struct {
	ctx        context.Context
	end        context.CancelFunc
	Config     *config.Config
	Server     *server.Server
	Registries *plugins.Registries

	stopFn     func() error
	stopStatus func()
	self       *running.Self
	// events delivers the notices of an embedded server to the program that runs it, nil for the standalone server.
	events *outbox

	// storing is set once the session stores serve, from when the sessions this process owns count as its work.
	storing atomic.Bool
	others  installuninstall.Others
	// daemon is the background service of this settings folder, which also stops and replaces the folder's server on request.
	daemon *install.Daemon

	// spills garbage-collects tool output files left by deleted sessions.
	spills tools.Collector

	// exitCode is the status a standalone server ends with once it stops, zero for an ordinary stop (exitWith). An embedded server ends
	// no process, and launch.RestartExit there means its program starts it again.
	exitCode atomic.Int32
	// ordered settles once what a termination signal means under the service manager (stopOrdered), before the chat apps are told
	ordered sync.Once
	// reporter is the status reporter told goodbye before the idle watcher suspends this machine.
	reporter gateway.Goodbyer
	// awaitDoctor and awaitStatus wait until a window's client has its doctor or status ask stream recorded on this server, so a client
	// in this process makes its first doctor or status call with its own part included.
	awaitDoctor func(ctx context.Context, window string) error
	awaitStatus func(ctx context.Context, window string) error

	nw *network.Network
	lg *logs.Logs
	di *diagnostics.Diagnostics
	pr *profile.Profiles
	rm *remote.Remote
	p  *provider.Provider
	t  *transport.Transport
	cr *credentials.Credentials
	m  *models.Models
	hk *hooks.Hooks
	tl *tools.Tools
	s  *sessions.Sessions
	sl *slash.Slash
	pm *prompt.Prompt
	w  *web.Web
	ax *auxiliary.Auxiliary
	ap *approvals.Approvals
	tm *terminal.Terminal
	pk *packages.Packages
	sk *skills.Skills
	mc *mcp.MCP
	cx *contexts.Contexts
	ln *launch.Launch
	wt *worktrees.Worktrees
	pj *projects.Projects
	sc *secrets.Secrets
	va *vault.Vault
	br *browser.Browser
	bd *botdesktop.Desktop
	dl *delegation.Delegation
	gn *generation.Generation
	sp *speech.Speech
	vo *speechvoice.Voice
	rn *runner.Runner
	ga *access.Access
	gw *gateway.Gateway
	ah *api.API
	eh *acp.ACP
	ex *extensions.Extensions
	mh *memory.Memory
	pe *peers.Peers
	dr *doctor.Doctor
	su *status.Status
	au *security.Security
	bk *backup.Backup
	un *uninstall.Uninstall
	up *update.Updater
	sh *shellpath.ShellPath
	mg *migrate.Migrate
	dg *debug.Debug
	lh *languages.Languages
	mo *monitoring.Monitoring
	tk *tokenizers.Tokenizers
	tj *trajectories.Trajectories
	rf *references.References
	ps *pause.Pause
	gr *msgraph.Graph
	rd *redact.Redaction
	fr *setup.Setup
	px *proxy.Proxy
}

// Stop releases every constructed host in shutdown order.
func (p *Program) Stop() error {
	return p.stopFn()
}
