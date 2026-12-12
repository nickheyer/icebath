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
	"github.com/nickheyer/icebath/v2/internal/proxy"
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

// Registries collects the headless feature registries available to plugins.
type Registries struct {
	// Configuration sections and settings.
	Config *config.Config
	// Connect services mounted by the server.
	Server *server.Registry
	// Connected client windows. When a window closes, active sessions transfer to the next connected window.
	Windows *server.Windows
	// CLI commands.
	CLI *cli.Registry
	// Profile lifecycle handlers for switching and deleting profiles.
	Profile *profile.Registry
	// Model provider types available to profiles.
	Provider *provider.Registry
	// CLI provider sign-in handlers run by auth add.
	SignIns *providercli.Registry
	// HTTP clients for provider API formats.
	Transport *transport.Registry
	// Provider account credentials.
	Credentials *credentials.Registry
	// Provider model catalogs.
	Models *models.Registry
	// Agent tools, client display metadata, and approval risk declarations.
	Tools *tools.Registry
	// Approval prompt channels and shared command guards.
	Approvals *approvals.Registry
	// Session storage backends.
	Sessions *sessions.Registry
	// Server-side slash commands.
	Slash *slash.Registry
	// System prompt sections.
	Prompt *prompt.Registry
	// Web search and page-fetching providers.
	Web *web.Registry
	// Auxiliary tasks that run on helper models and their settings.
	Auxiliary *auxiliary.Registry
	// Command execution environments and background process hosts for sessions.
	Terminal *terminal.Registry
	// Plugin-provided and bundled skills.
	Skills *skills.Registry
	// Installable and built-in MCP server definitions.
	MCP *mcp.Registry
	// Required system tools, runtimes, and Python dependencies managed by the package installer.
	Packages *packages.Registry
	// Context compaction engines that fit conversations within model token limits.
	Contexts *contexts.Registry
	// CLI launch flags and application lifecycle hooks.
	Launch *launch.Registry
	// Git worktree maintenance hooks and session worktree management.
	Worktrees *worktrees.Registry
	// Project directory groups and bound task board integrations.
	Projects *projects.Registry
	// Secret stores (such as Bitwarden and 1Password) that supply profile environment variables.
	Secrets *secrets.Registry
	// Subcommands under icebath secrets.
	SecretCommands *cli.Registry
	// Password managers supplying website credentials to each profile's autofill vault.
	Vault *vault.Registry
	// Local Chromium and cloud browser providers.
	Browser *browser.Registry
	// Delegation backends that route delegate_task execution to subagent environments.
	Delegation *delegation.Registry
	// Bot Desktop lifecycle handlers and virtual screen management.
	Desktop *botdesktop.Registry
	// Image and video generation providers (such as FAL and OpenAI).
	Generation *generation.Registry
	// Agent lifecycle hook callbacks and dispatcher.
	Hooks *hooks.Registry
	// Change signals raised by the features that own a list, heard by the streams that tell clients to fetch it again.
	Changes *hooks.Changes
	// Text-to-speech voices, speech recognizers, and wake-word engines.
	Speech *speech.Registry
	// Non-interactive run sources, agents, and delivery targets.
	Runner *runner.Registry
	// Extension runtimes and per-profile installed extensions.
	Extensions *extensions.Registry
	// External memory services, pending writes, and per-profile agent notes.
	Memory *memory.Registry
	// Chat platform integrations (such as Telegram and Slack) and message handlers.
	Gateway *gateway.Registry
	// HTTP API handlers, extension routes, and per-profile API state.
	API *api.Registry
	// Agent Client Protocol handlers and per-session editor settings.
	ACP *acp.Registry
	// Peer-to-peer features, remote icebath instances, and shared rooms.
	Peers *peers.Registry
	// Diagnostic checks and repairs executed by doctor.
	Doctor *doctor.Registry
	// Status report sections and log file locations.
	Status *status.Registry
	// Security audit checks for feature configuration and installed packages.
	Security *security.Registry
	// Backup file manifests and backup/restore orchestration.
	Backup *backup.Registry
	// Feature cleanup paths outside profile directories for uninstallation.
	Uninstall *uninstall.Registry
	// Debug report paste providers and tracked paste history.
	Debug *debug.Registry
	// Extension language packs and per-profile or per-request locale resolution.
	Languages *languages.Registry
	// Feature metrics, telemetry events, and collector export.
	Monitoring *monitoring.Registry
	// Importers for external agent configurations (such as Claude Code).
	Migrate *migrate.Registry
	// Session trajectory recording, compression, and upload handlers.
	Trajectories *trajectories.Registry
	// Model tokenizers and shared token counting.
	Tokenizers *tokenizers.Registry
	// @-mention reference prefixes (such as @file:), expansion, and autocomplete.
	References *references.Registry
	// Pause and resume handlers for background features during an emergency stop.
	Pause *pause.Registry
	// Microsoft Graph client, webhook receiver, and subscription management.
	Graph *msgraph.Registry
	// Custom redaction patterns applied to logs, debug reports, and outbound text.
	Redaction *redact.Registry
	// First-run onboarding steps and reset targets.
	Setup *setup.Registry
	// Provider sign-ins the local sign-in proxy forwards requests with.
	Proxy *proxy.Registry
	// Shared values produced by headless facets for downstream plugin facets.
	Made *Made
}

// Made stores values produced by headless facets so later facets can look them up by type.
type Made struct {
	values []any
}

// Keep stores a value for facets registered later.
func (m *Made) Keep(value any) {
	m.values = append(m.values, value)
}

// Find returns the registered T value, panicking if none exists.
func Find[T any](m *Made) T {
	for _, value := range m.values {
		if found, ok := value.(T); ok {
			return found
		}
	}
	panic("plugins: missing registered " + reflect.TypeFor[T]().String() + " for downstream facets")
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
	px *proxy.Proxy,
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
		Changes:        hooks.NewChanges(),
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
		Proxy:          &px.Registry,
		Made:           &Made{},
	}
}
