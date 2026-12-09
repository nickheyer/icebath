package plugins

import (
	"reflect"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretscli "github.com/nickheyer/icebath/v2/internal/secrets/cli"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
)

// Registries is the set of headless registries a plugin can add to, one registry per feature
type Registries struct {
	// Settings sections and their settings
	Config *config.Config
	// Connect services the server mounts
	Server *server.Registry
	// Windows that reach the server. When a window is gone, the next window that writes its sessions takes them
	Windows *server.Windows
	// Commands for the command line
	CLI *cli.Registry
	// Each feature's work when the profile in use changes, and when a profile is deleted
	Profile *profile.Registry
	// Kinds of model provider a profile can have
	Provider *provider.Registry
	// Ways to sign in provider accounts from the command line, which auth add runs
	SignIns *providercli.Registry
	// Clients for each provider API format
	Transport *transport.Registry
	// Credentials for provider accounts
	Credentials *credentials.Registry
	// Model lists for providers
	Models *models.Registry
	// Tools the agent can call, the way a client shows each, and the risks they ask approval for
	Tools *tools.Registry
	// Channels approval prompts can go through. The host gives the approvals and command guards every tool shares
	Approvals *approvals.Registry
	// Session stores
	Sessions *sessions.Registry
	// Slash commands the server runs
	Slash *slash.Registry
	// Sections for the agent's system prompt
	Prompt *prompt.Registry
	// Services that answer web searches and read pages
	Web *web.Registry
	// Side jobs that run on helper models, each with its settings
	Auxiliary *auxiliary.Registry
	// Places where the agent's commands run. The host gives the environments and background processes that sessions use
	Terminal *terminal.Registry
	// Skills that plugins bring beside the skills a user wrote, for example the bundled set
	Skills *skills.Registry
	// MCP servers that plugins offer for install, or ship ready to connect
	MCP *mcp.Registry
	// Tools, runtimes and Python dependency sets that features need on this machine. The host gives the package manager that installs them
	Packages *packages.Registry
	// Engines that keep long conversations within the model's limit, for example the built-in compressor
	Contexts *contexts.Registry
	// Flags for launching the app from the command line, and each feature's work around the app while it runs
	Launch *launch.Registry
	// Upkeep that features working in git worktrees add. The host gives the trees where sessions work
	Worktrees *worktrees.Registry
	// Task boards that features bind to projects and keep current. The host gives the named folder groups where sessions work
	Projects *projects.Registry
	// Secret stores that supply keys and other variables, for example Bitwarden and 1Password. The host gives the environment each profile
	// reads
	Secrets *secrets.Registry
	// Commands for the secret stores, under icebath secrets
	SecretCommands *cli.Registry
	// Password managers that supply website accounts to the autofill vault. The host gives each profile's vault
	Vault *vault.Registry
	// Cloud browser services and browsers that keep their own pages. The host gives this machine's Chromium
	Browser *browser.Registry
	// Backends that route delegate_task work to the place where its subagents run, for example the default backend that follows the
	// delegation settings
	Delegation *delegation.Registry
	// Each feature's work when a profile's Bot Desktop comes up, goes down or changes owner. The host gives the screens themselves
	Desktop *botdesktop.Registry
	// Services that draw pictures and make videos, for example FAL and OpenAI. The host gives the service each profile uses
	Generation *generation.Registry
	// Callbacks set on the agent's lifecycle hook points, for example the user's shell hooks. The host gives the code that fires them
	Hooks *hooks.Registry
	// Voices that read text aloud, recognizers that turn speech into text and engines that hear a wake word. The host gives the pipelines
	// behind text_to_speech, transcription and voice mode
	Speech *speech.Registry
	// Delivery targets, sources for runs and the agent that drives them. The host is the single way a feature starts a session nobody types
	// into, waits for its reply and delivers it
	Runner *runner.Registry
	// Runtimes for the code in installed extensions, and the kinds of things that code registers. The host gives the extensions each
	// profile installed
	Extensions *extensions.Registry
	// Kinds of outside service that remember for the agent. The host gives each profile's notes, the writes that wait for the user and the
	// service each profile uses
	Memory *memory.Registry
	// Chat apps where people write to the agent, for example Telegram and Slack, and the code that answers them. The host gives each
	// profile's connections to its apps and their chats
	Gateway *gateway.Registry
	// Routes served beside the API routes for programs that reach a profile over HTTP, for example the scheduled jobs, and the code that
	// answers them, for example the agent behind an OpenAI client's requests. The host gives the data the API keeps for each profile
	API *api.Registry
	// Session settings that a user changes from their code editor, for example the model that answers the session, and the code that answers
	// editors following sessions over the Agent Client Protocol. The host gives the editor settings kept with a session
	ACP *acp.Registry
	// Features that rely on a profile's peers, for example rooms shared with a peer. The host gives the other icebath installs each profile
	// reaches and the bots there
	Peers *peers.Registry
	// Checks and repairs each feature runs on this install. The host gives the runs for those checks
	Doctor *doctor.Registry
	// Report lines that each feature adds to this install's report, and the log files it keeps. The host gives that report
	Status *status.Registry
	// Risks each feature can add to this install through its setup, and the packages each feature runs. The host gives the audit that covers
	// them
	Security *security.Registry
	// Data files that each feature keeps on disk, and which parts a backup includes. The host gives the installation's backups and restores
	Backup *backup.Registry
	// Leftover files from each feature on this computer, outside the profile folders. The host removes icebath from the computer
	Uninstall *uninstall.Registry
	// Paste services that share a debug report, for example paste.rs. The host gives the reports and the pastes kept for later deletion
	Debug *debug.Registry
	// Language packs that extensions bring. The host gives the languages each profile speaks and the language for each request, window and
	// chat
	Languages *languages.Registry
	// Metrics that each feature takes, and the events it reports. The host exports them to a collector and replaces names with ids
	Monitoring *monitoring.Registry
	// Other agent programs with a setup a profile can import, for example Claude Code, and the features that take in each part. The host
	// gives each profile's imports
	Migrate *migrate.Registry
	// Trajectory files each feature keeps, for example batch files. The host saves session trajectories when replies end, uploads them and
	// compresses them to a token budget
	Trajectories *trajectories.Registry
	// Tokenizers for the models each provider serves. The host gives the single token count every feature reads
	Tokenizers *tokenizers.Registry
	// Reference prefixes that a user writes after an @ in a message, for example @file:, with the content each prefix attaches. The host
	// expands every message and completes the text typed after an @
	References *references.Registry
	// Work that self-starting features pause while icebath is paused, and the way each resumes. The host says whether an emergency stop
	// pauses a profile now
	Pause *pause.Registry
	// Subscriptions to Microsoft Graph that each feature keeps, with their notifications. The host gives the single Graph client, the
	// subscription keeper and the receiver for Microsoft's posts
	Graph *msgraph.Registry
	// Patterns added to the masked text, for example patterns from extensions. The host applies them in the single redaction for logs, debug
	// reports and anything that leaves this computer
	Redaction *redact.Registry
	// Setup steps each feature offers, and the parts a blank slate turns off. The host gives each profile's first run
	Setup *setup.Registry
	// Values that a plugin's headless facets made for the plugin's facets registered later, for example the flags a launch gave
	Made *Made
}

// Made keeps values for facets that are registered after their plugin's headless facets, for example the screens a terminal app adds. Each
// value is found again by its type
type Made struct {
	values []any
}

// Keep adds a value for the facets registered later
func (m *Made) Keep(value any) {
	m.values = append(m.values, value)
}

// Find returns the kept value with type T. It panics when no plugin kept such a value, because the headless facets must register first
func Find[T any](m *Made) T {
	for _, value := range m.values {
		if found, ok := value.(T); ok {
			return found
		}
	}
	panic("plugins: no plugin kept a " + reflect.TypeFor[T]().String() + " for its later facets")
}

func New(
	cfg *config.Config,
	srv *server.Server,
	c *cli.CLI,
	pr *profile.Profiles,
	p *provider.Provider,
	si *providercli.SignIns,
	t *transport.Transport,
	cr *credentials.Credentials,
	m *models.Models,
	tl *tools.Tools,
	s *sessions.Sessions,
	sl *slash.Slash,
	pm *prompt.Prompt,
	w *web.Web,
	ax *auxiliary.Auxiliary,
	tm *terminal.Terminal,
	sk *skills.Skills,
	mc *mcp.MCP,
	ap *approvals.Approvals,
	pk *packages.Packages,
	cx *contexts.Contexts,
	ln *launch.Launch,
	wt *worktrees.Worktrees,
	pj *projects.Projects,
	sc *secrets.Secrets,
	scc *secretscli.Commands,
	va *vault.Vault,
	br *browser.Browser,
	bd *botdesktop.Desktop,
	dl *delegation.Delegation,
	gn *generation.Generation,
	hk *hooks.Hooks,
	sp *speech.Speech,
	rn *runner.Runner,
	ex *extensions.Extensions,
	mh *memory.Memory,
	gw *gateway.Gateway,
	ah *api.API,
	eh *acp.ACP,
	pe *peers.Peers,
	dr *doctor.Doctor,
	su *status.Status,
	au *security.Security,
	bk *backup.Backup,
	un *uninstall.Uninstall,
	dg *debug.Debug,
	lh *languages.Languages,
	mo *monitoring.Monitoring,
	mg *migrate.Migrate,
	tj *trajectories.Trajectories,
	tk *tokenizers.Tokenizers,
	rf *references.References,
	ps *pause.Pause,
	gr *msgraph.Graph,
	rd *redact.Redaction,
	st *setup.Setup,
) *Registries {
	return &Registries{
		Config:         cfg,
		Server:         &srv.Registry,
		Windows:        srv.Windows,
		CLI:            &c.Registry,
		Profile:        &pr.Registry,
		Provider:       &p.Registry,
		SignIns:        &si.Registry,
		Transport:      &t.Registry,
		Credentials:    &cr.Registry,
		Models:         &m.Registry,
		Tools:          &tl.Registry,
		Sessions:       &s.Registry,
		Slash:          &sl.Registry,
		Prompt:         &pm.Registry,
		Web:            &w.Registry,
		Auxiliary:      &ax.Registry,
		Terminal:       &tm.Registry,
		Skills:         &sk.Registry,
		MCP:            &mc.Registry,
		Approvals:      &ap.Registry,
		Packages:       &pk.Registry,
		Contexts:       &cx.Registry,
		Launch:         &ln.Registry,
		Worktrees:      &wt.Registry,
		Projects:       &pj.Registry,
		Secrets:        &sc.Registry,
		SecretCommands: &scc.Registry,
		Vault:          &va.Registry,
		Browser:        &br.Registry,
		Desktop:        &bd.Registry,
		Delegation:     &dl.Registry,
		Generation:     &gn.Registry,
		Hooks:          &hk.Registry,
		Speech:         &sp.Registry,
		Runner:         &rn.Registry,
		Extensions:     &ex.Registry,
		Memory:         &mh.Registry,
		Gateway:        &gw.Registry,
		API:            &ah.Registry,
		ACP:            &eh.Registry,
		Peers:          &pe.Registry,
		Doctor:         &dr.Registry,
		Status:         &su.Registry,
		Security:       &au.Registry,
		Backup:         &bk.Registry,
		Uninstall:      &un.Registry,
		Debug:          &dg.Registry,
		Languages:      &lh.Registry,
		Monitoring:     &mo.Registry,
		Migrate:        &mg.Registry,
		Trajectories:   &tj.Registry,
		Tokenizers:     &tk.Registry,
		References:     &rf.Registry,
		Pause:          &ps.Registry,
		Graph:          &gr.Registry,
		Redaction:      &rd.Registry,
		Setup:          &st.Registry,
		Made:           &Made{},
	}
}
