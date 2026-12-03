package plugins

import (
	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/app"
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
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/peers"
	pluginsacp "github.com/nickheyer/icebath/v2/internal/plugins/acp"
	pluginsapi "github.com/nickheyer/icebath/v2/internal/plugins/api"
	pluginsapp "github.com/nickheyer/icebath/v2/internal/plugins/app"
	pluginsapprovals "github.com/nickheyer/icebath/v2/internal/plugins/approvals"
	pluginsauxiliary "github.com/nickheyer/icebath/v2/internal/plugins/auxiliary"
	pluginsbackup "github.com/nickheyer/icebath/v2/internal/plugins/backup"
	pluginsbotdesktop "github.com/nickheyer/icebath/v2/internal/plugins/botdesktop"
	pluginsbrowser "github.com/nickheyer/icebath/v2/internal/plugins/browser"
	pluginscli "github.com/nickheyer/icebath/v2/internal/plugins/cli"
	pluginsconnectors "github.com/nickheyer/icebath/v2/internal/plugins/connectors"
	pluginscontexts "github.com/nickheyer/icebath/v2/internal/plugins/contexts"
	pluginscredentials "github.com/nickheyer/icebath/v2/internal/plugins/credentials"
	pluginsdebug "github.com/nickheyer/icebath/v2/internal/plugins/debug"
	pluginsdelegation "github.com/nickheyer/icebath/v2/internal/plugins/delegation"
	pluginsdoctor "github.com/nickheyer/icebath/v2/internal/plugins/doctor"
	pluginsextensions "github.com/nickheyer/icebath/v2/internal/plugins/extensions"
	pluginsgateway "github.com/nickheyer/icebath/v2/internal/plugins/gateway"
	pluginsgeneration "github.com/nickheyer/icebath/v2/internal/plugins/generation"
	pluginshooks "github.com/nickheyer/icebath/v2/internal/plugins/hooks"
	pluginslanguages "github.com/nickheyer/icebath/v2/internal/plugins/languages"
	pluginslaunch "github.com/nickheyer/icebath/v2/internal/plugins/launch"
	pluginsmcp "github.com/nickheyer/icebath/v2/internal/plugins/mcp"
	pluginsmemory "github.com/nickheyer/icebath/v2/internal/plugins/memory"
	pluginsmigrate "github.com/nickheyer/icebath/v2/internal/plugins/migrate"
	pluginsmodels "github.com/nickheyer/icebath/v2/internal/plugins/models"
	pluginsmonitoring "github.com/nickheyer/icebath/v2/internal/plugins/monitoring"
	pluginsmsgraph "github.com/nickheyer/icebath/v2/internal/plugins/msgraph"
	pluginspackages "github.com/nickheyer/icebath/v2/internal/plugins/packages"
	pluginspause "github.com/nickheyer/icebath/v2/internal/plugins/pause"
	pluginspeers "github.com/nickheyer/icebath/v2/internal/plugins/peers"
	pluginsprofile "github.com/nickheyer/icebath/v2/internal/plugins/profile"
	pluginsprograms "github.com/nickheyer/icebath/v2/internal/plugins/programs"
	pluginsprojects "github.com/nickheyer/icebath/v2/internal/plugins/projects"
	pluginsprompt "github.com/nickheyer/icebath/v2/internal/plugins/prompt"
	pluginsprovider "github.com/nickheyer/icebath/v2/internal/plugins/provider"
	pluginsredaction "github.com/nickheyer/icebath/v2/internal/plugins/redaction"
	pluginsreferences "github.com/nickheyer/icebath/v2/internal/plugins/references"
	pluginsrunner "github.com/nickheyer/icebath/v2/internal/plugins/runner"
	pluginssecretcommands "github.com/nickheyer/icebath/v2/internal/plugins/secretcommands"
	pluginssecrets "github.com/nickheyer/icebath/v2/internal/plugins/secrets"
	pluginssecretstores "github.com/nickheyer/icebath/v2/internal/plugins/secretstores"
	pluginssecurity "github.com/nickheyer/icebath/v2/internal/plugins/security"
	pluginsserver "github.com/nickheyer/icebath/v2/internal/plugins/server"
	pluginssessions "github.com/nickheyer/icebath/v2/internal/plugins/sessions"
	pluginssetup "github.com/nickheyer/icebath/v2/internal/plugins/setup"
	pluginssignins "github.com/nickheyer/icebath/v2/internal/plugins/signins"
	pluginsskills "github.com/nickheyer/icebath/v2/internal/plugins/skills"
	pluginsslash "github.com/nickheyer/icebath/v2/internal/plugins/slash"
	pluginsspeech "github.com/nickheyer/icebath/v2/internal/plugins/speech"
	pluginsstatus "github.com/nickheyer/icebath/v2/internal/plugins/status"
	pluginsterminal "github.com/nickheyer/icebath/v2/internal/plugins/terminal"
	pluginstokenizers "github.com/nickheyer/icebath/v2/internal/plugins/tokenizers"
	pluginstools "github.com/nickheyer/icebath/v2/internal/plugins/tools"
	pluginstrajectories "github.com/nickheyer/icebath/v2/internal/plugins/trajectories"
	pluginstransport "github.com/nickheyer/icebath/v2/internal/plugins/transport"
	pluginsuninstall "github.com/nickheyer/icebath/v2/internal/plugins/uninstall"
	pluginsvault "github.com/nickheyer/icebath/v2/internal/plugins/vault"
	pluginsviews "github.com/nickheyer/icebath/v2/internal/plugins/views"
	pluginsweb "github.com/nickheyer/icebath/v2/internal/plugins/web"
	pluginsworktrees "github.com/nickheyer/icebath/v2/internal/plugins/worktrees"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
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
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
)

// What a plugin can add to icebath, one registry per feature
type Registries struct {
	// Settings sections and their settings
	Config *config.Config
	// Connect services the server mounts
	Server *server.Registry
	// The windows that reach the server, whose sessions go to the next window that writes them once they are gone
	Windows *server.Windows
	// Screens of the terminal app: windows, dialogs, slash commands, keys and the settings they follow
	App *app.Registry
	// Commands of the command line
	CLI *cli.Registry
	// What each feature does when the profile in use changes, and when one is deleted
	Profile *profile.Registry
	// Kinds of model provider a profile can have
	Provider *provider.Registry
	// Ways to sign in the accounts of a kind of provider from the providers screen
	Connectors *providerapp.Registry
	// Ways to sign the accounts of a kind of provider in from the command line, which auth add runs
	SignIns *providercli.Registry
	// Clients for each provider API format
	Transport *transport.Registry
	// Credentials of the accounts of providers
	Credentials *credentials.Registry
	// Model lists of providers
	Models *models.Registry
	// Tools the agent can call, with how the app shows them and the risks they ask approval for
	Tools *tools.Registry
	// Channels approval prompts can go through, and through the host the approvals and command guards every tool shares
	Approvals *approvals.Registry
	// Session stores
	Sessions *sessions.Registry
	// Slash commands the server runs
	Slash *slash.Registry
	// Sections of the agent's system prompt
	Prompt *prompt.Registry
	// How a window shows the calls of tools whose arguments and text are not the best way to read them
	Views *toolsapp.Registry
	// Services that answer web searches and read pages
	Web *web.Registry
	// Side jobs that run on helper models, each with its settings
	Auxiliary *auxiliary.Registry
	// Places the agent's commands run, and through the host the environments and background processes of sessions
	Terminal *terminal.Registry
	// Skills plugins bring, such as the bundled ones, beside the user's own
	Skills *skills.Registry
	// MCP servers plugins offer for install, or ship to connect without one
	MCP *mcp.Registry
	// Tools, runtimes and Python dependency sets features need on this machine, and through the host the package manager that installs them
	Packages *packages.Registry
	// Engines that keep long conversations within the model's limit, such as the built-in compressor
	Contexts *contexts.Registry
	// Flags of the launch of the app from the command line, and what features do around it as it runs
	Launch *launch.Registry
	// What features that work in git worktrees add to their upkeep, and through the host the trees sessions work in
	Worktrees *worktrees.Registry
	// What features that keep boards of tasks bind to projects and hear of their changes, and through the host the named groups of folders
	// sessions work in
	Projects *projects.Registry
	// Secret stores keys and other variables come from, such as Bitwarden and 1Password, and through the host the environment each profile reads
	Secrets *secrets.Registry
	// Commands of the secret stores, under icebath secrets
	SecretCommands *cli.Registry
	// How the secret stores screen shows each store and what it can do with it
	SecretStores *secretsapp.Registry
	// Password managers the autofill vault reads website accounts from, and through the host the vault of each profile
	Vault *vault.Registry
	// Cloud browser services and browsers that hold pages of their own, and through the host the Chromium of this machine
	Browser *browser.Registry
	// Backends that route the tasks of delegate_task to where their subagents run, such as the default one following the delegation settings
	Delegation *delegation.Registry
	// What features do as a profile's Bot Desktop comes up, goes down or changes hands, and through the host the screens themselves
	Desktop *botdesktop.Registry
	// Services that draw pictures and make videos, such as FAL and OpenAI, and through the host the one each profile uses
	Generation *generation.Registry
	// Callbacks set on the agent's lifecycle hook points, such as the user's shell hooks, and through the host what fires them
	Hooks *hooks.Registry
	// Voices that read text aloud, recognizers that turn speech into text and engines that hear a wake word, and through the host the
	// pipelines text_to_speech, transcription and voice mode run on
	Speech *speech.Registry
	// Delivery targets, sources of runs and the agent that drives them, through the host the one way a feature starts a session nobody types
	// into, waits for its reply and delivers it
	Runner *runner.Registry
	// Forms the code of installed extensions runs in and the kinds of things it registers, and through the host the extensions each profile
	// installed
	Extensions *extensions.Registry
	// Kinds of outside service that remember for the agent, and through the host the notes of each profile, the writes waiting for the
	// user and the service each profile uses
	Memory *memory.Registry
	// Rows features add to the pages of their programs in Programs, such as where each is set up
	Programs *packagesapp.Registry
	// Chat apps people write to the agent on, such as Telegram and Slack, and what answers them, and through the host the connections each
	// profile keeps to its apps and the chats they talk in
	Gateway *gateway.Registry
	// Routes the programs that reach a profile over HTTP are served beside those of the API, such as the scheduled jobs, and what answers
	// them, such as the agent behind the requests of an OpenAI client; and through the host what the API keeps of each profile
	API *api.Registry
	// What a person sets on a session from their code editor, such as the model that answers it, and what answers the editors that
	// follow sessions over the Agent Client Protocol, and through the host what an editor set kept among the settings of a session
	ACP *acp.Registry
	// What features count on the peers of a profile for, such as rooms shared with one, and through the host the other icebaths each
	// profile reaches and the bots there
	Peers *peers.Registry
	// What each feature checks of this install and repairs, and through the host the runs of those checks
	Doctor *doctor.Registry
	// What each feature says of itself in the report of this install and the log files it keeps, and through the host that report
	Status *status.Registry
	// What can make this install unsafe as each feature is set up, and the packages each runs, and through the host the audit of them
	Security *security.Registry
	// What each feature keeps on disk and what of it a backup holds, and through the host the backups and restores of the installation
	Backup *backup.Registry
	// What each feature leaves on this computer outside the folders of the profiles, and through the host the removal of icebath from it
	Uninstall *uninstall.Registry
	// Paste services a debug report is shared through, such as paste.rs, and through the host the reports and the pastes kept to be deleted
	Debug *debug.Registry
	// Language packs extensions bring, and through the host the languages each profile speaks and which one each request, window and chat
	// speaks
	Languages *languages.Registry
	// What each feature measures of itself and the events it tells of, and through the host their export to a collector and the ids what a
	// person named leaves as
	Monitoring *monitoring.Registry
	// Other agent programs whose setup a profile can bring in, such as Claude Code, and the features that take in each thing they hold, and
	// through the host the imports of each profile
	Migrate *migrate.Registry
	// Files of trajectories each feature keeps, such as those of batches, and through the host the trajectories of sessions saved as their
	// replies end, their upload and their compression to a token budget
	Trajectories *trajectories.Registry
	// Which tokenizer each model of a provider counts with, and through the host the one count of tokens every feature reads
	Tokenizers *tokenizers.Registry
	// Prefixes a person writes after an @ in a message, such as @file:, and what each attaches, and through the host the one expansion
	// every message goes through and the completion of what is typed after an @
	References *references.Registry
	// What each feature that starts work on its own holds while icebath is paused and how it takes it up again, and through the host whether a
	// stop of the emergency stop holds a profile now
	Pause *pause.Registry
	// What each feature subscribes to in Microsoft Graph and takes the notifications of, and through the host the one Graph client, the
	// keeper of the subscriptions and the receiver of what Microsoft posts
	Graph *msgraph.Registry
	// Patterns added to what is masked, such as those of extensions, and through the host the one redaction of logs, debug reports and
	// what leaves this computer, which puts them in force
	Redaction *redact.Registry
	// Steps of setting icebath up each feature offers and what the blank slate turns off of it, and through the host the first run of each
	// profile
	Setup *setup.Registry
}

func New(
	cfg *config.Config,
	srv *server.Server,
	a *app.App,
	c *cli.CLI,
	pr *profile.Profiles,
	p *provider.Provider,
	cn *providerapp.Connectors,
	si *providercli.SignIns,
	t *transport.Transport,
	cr *credentials.Credentials,
	m *models.Models,
	tl *tools.Tools,
	s *sessions.Sessions,
	sl *slash.Slash,
	pm *prompt.Prompt,
	tv *toolsapp.Views,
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
	ss *secretsapp.Stores,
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
	pg *packagesapp.Programs,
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
		Config:      cfg,
		Server:      pluginsserver.Register(srv),
		Windows:     srv.Windows,
		App:         pluginsapp.Register(a),
		CLI:         pluginscli.Register(c),
		Profile:     pluginsprofile.Register(pr),
		Provider:    pluginsprovider.Register(p),
		Connectors:  pluginsconnectors.Register(cn),
		SignIns:     pluginssignins.Register(si),
		Transport:   pluginstransport.Register(t),
		Credentials: pluginscredentials.Register(cr),
		Models:      pluginsmodels.Register(m),
		Tools:       pluginstools.Register(tl),
		Sessions:    pluginssessions.Register(s),
		Slash:       pluginsslash.Register(sl),
		Prompt:      pluginsprompt.Register(pm),
		Views:       pluginsviews.Register(tv),
		Web:         pluginsweb.Register(w),
		Auxiliary:   pluginsauxiliary.Register(ax),
		Terminal:    pluginsterminal.Register(tm),
		Skills:      pluginsskills.Register(sk),
		MCP:         pluginsmcp.Register(mc),
		Approvals:   pluginsapprovals.Register(ap),
		Packages:    pluginspackages.Register(pk),
		Contexts:    pluginscontexts.Register(cx),
		Launch:      pluginslaunch.Register(ln),
		Worktrees:   pluginsworktrees.Register(wt),
		Projects:    pluginsprojects.Register(pj),

		Secrets:        pluginssecrets.Register(sc),
		SecretCommands: pluginssecretcommands.Register(scc),
		SecretStores:   pluginssecretstores.Register(ss),
		Vault:          pluginsvault.Register(va),
		Browser:        pluginsbrowser.Register(br),
		Desktop:        pluginsbotdesktop.Register(bd),
		Delegation:     pluginsdelegation.Register(dl),
		Generation:     pluginsgeneration.Register(gn),
		Hooks:          pluginshooks.Register(hk),
		Speech:         pluginsspeech.Register(sp),
		Runner:         pluginsrunner.Register(rn),
		Extensions:     pluginsextensions.Register(ex),
		Memory:         pluginsmemory.Register(mh),
		Programs:       pluginsprograms.Register(pg),
		Gateway:        pluginsgateway.Register(gw),
		API:            pluginsapi.Register(ah),
		ACP:            pluginsacp.Register(eh),
		Peers:          pluginspeers.Register(pe),
		Doctor:         pluginsdoctor.Register(dr),
		Status:         pluginsstatus.Register(su),
		Security:       pluginssecurity.Register(au),
		Backup:         pluginsbackup.Register(bk),
		Uninstall:      pluginsuninstall.Register(un),
		Debug:          pluginsdebug.Register(dg),
		Languages:      pluginslanguages.Register(lh),
		Monitoring:     pluginsmonitoring.Register(mo),
		Migrate:        pluginsmigrate.Register(mg),
		Trajectories:   pluginstrajectories.Register(tj),
		Tokenizers:     pluginstokenizers.Register(tk),
		References:     pluginsreferences.Register(rf),
		Pause:          pluginspause.Register(ps),
		Graph:          pluginsmsgraph.Register(gr),
		Redaction:      pluginsredaction.Register(rd),
		Setup:          pluginssetup.Register(st),
	}
}
