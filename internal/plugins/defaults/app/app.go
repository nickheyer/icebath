package defaultsapp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	pluginsapp "github.com/nickheyer/icebath/v2/internal/plugins/app"
	agentapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/app"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	botsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/app"
	roomsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/app"
	batchapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/app"
	cronapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/app"
	kanbanapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/app"
	loopsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/app"
	teamspipelineapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/app"
	webhooksapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/app"
	petapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/app"
	ironproxyapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/app"
	ironproxyprograms "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/app/programs"
	installedapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/app"
	signinsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/signins/app"
	diskcleanupapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/app"
	langfuseapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/app"
	nemorelayapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/app"
	securityguidanceapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/app"
	shellhooksapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/app"
	byteroverapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/app"
	notesapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/app"
	retaindbapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb/app"
	anthropicapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/app"
	antigravityapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/app"
	azurefoundryapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/app"
	bedrockapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/app"
	githubcopilotapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/app"
	llamacppapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/app"
	llamacppprograms "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/app/programs"
	minimaxapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/app"
	openaiapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/app"
	openrouterapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/app"
	qwenoauthapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/app"
	vertexapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/app"
	xaiapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/app"
	bitwardenapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/app"
	bitwardenprograms "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/app/programs"
	onepasswordapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/app"
	curatorapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/app"
	designapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/app"
	skillsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/app"
	browserapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/app"
	camofoxapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/app"
	checkpointsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/app"
	clarifyapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/clarify/app"
	codeexecapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/codeexec/app"
	computeruseapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/app"
	computeruseprograms "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/app/programs"
	filesapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/app"
	generateapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/app"
	googlemeetapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/app"
	lspapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/app"
	mcpapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/app"
	projectsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/app"
	sessionsearchapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/sessionsearch/app"
	spotifyapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/app"
	terminalapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/app"
	todoapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/todo/app"
	ttsapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/tts/app"
	verifyapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/app"
	visionapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/vision/app"
	webapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/app"
	worktreesapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/app"
	worktreeslaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/worktrees/launch"
	xsearchapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/xsearch/app"
	codexappserverapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/app"
	codexappserverprograms "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/app/programs"
	codexappserverviews "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/app/views"
	relayapp "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/app"
)

// Register adds the terminal app facets that plugins provide, in the category and plugin order the headless registration uses. The
// headless facets must be registered first, because some facets here use values that the headless registration made
func Register(registries *pluginsapp.Registries) {
	agents(registries)
	tools(registries)
	modelproviders(registries)
	transports(registries)
	skills(registries)
	secrets(registries)
	egress(registries)
	memory(registries)
	hooks(registries)
	automation(registries)
	extensions(registries)
	companions(registries)
}

func agents(registries *pluginsapp.Registries) {
	agentapp.Register(registries.App, registries.Views, plugins.Find[*agentlaunch.Asked](registries.Made), registries.Speech.Host())
	roomsapp.Register(registries.App)
	botsapp.Register(registries.App)
}

func tools(registries *pluginsapp.Registries) {
	terminalapp.Register(registries.App, registries.Views)
	lspapp.Register(registries.App)
	filesapp.Register(registries.Views)
	clarifyapp.Register(registries.Views)
	visionapp.Register(registries.Views)
	todoapp.Register(registries.Views)
	webapp.Register(registries.App, registries.Views)
	xsearchapp.Register(registries.Views)
	spotifyapp.Register(registries.App, registries.Views)
	sessionsearchapp.Register(registries.Views)
	mcpapp.Register(registries.App, registries.Views)
	checkpointsapp.Register(registries.App)
	projectsapp.Register(registries.App)
	worktreesapp.Register(registries.App, plugins.Find[*worktreeslaunch.Trees](registries.Made))
	codeexecapp.Register(registries.Views)
	computeruseapp.Register(registries.App, registries.Views)
	computeruseprograms.Register(registries.Programs)
	browserapp.Register(registries.App, registries.Views)
	googlemeetapp.Register(registries.App)
	camofoxapp.Register(registries.Views)
	verifyapp.Register(registries.App, registries.Views)
	generateapp.Register(registries.App, registries.Views)
	ttsapp.Register(registries.Views)
}

func modelproviders(registries *pluginsapp.Registries) {
	openaiapp.Register(registries.Connectors)
	xaiapp.Register(registries.Connectors)
	qwenoauthapp.Register(registries.Connectors)
	llamacppapp.Register(registries.Connectors)
	llamacppprograms.Register(registries.Programs)
	githubcopilotapp.Register(registries.Connectors)
	antigravityapp.Register(registries.Connectors)
	minimaxapp.Register(registries.Connectors)
	anthropicapp.Register(registries.Connectors)
	bedrockapp.Register(registries.Connectors)
	vertexapp.Register(registries.Connectors)
	azurefoundryapp.Register(registries.Connectors)
	openrouterapp.Register(registries.Connectors)
}

func transports(registries *pluginsapp.Registries) {
	codexappserverviews.Register(registries.Views)
	codexappserverapp.Register(registries.Connectors)
	codexappserverprograms.Register(registries.Programs)
	relayapp.Register(registries.App)
}

func skills(registries *pluginsapp.Registries) {
	designapp.Register(registries.App)
	skillsapp.Register(registries.App, registries.Views)
	curatorapp.Register(registries.App)
}

func secrets(registries *pluginsapp.Registries) {
	onepasswordapp.Register(registries.SecretStores)
	bitwardenapp.Register(registries.SecretStores)
	bitwardenprograms.Register(registries.Programs)
}

func egress(registries *pluginsapp.Registries) {
	ironproxyapp.Register(registries.App)
	ironproxyprograms.Register(registries.Programs)
}

func memory(registries *pluginsapp.Registries) {
	notesapp.Register(registries.Views)
	retaindbapp.Register(registries.Views)
	byteroverapp.Register(registries.Views)
}

func hooks(registries *pluginsapp.Registries) {
	shellhooksapp.Register(registries.App)
	langfuseapp.Register(registries.App)
	diskcleanupapp.Register(registries.App)
	securityguidanceapp.Register(registries.App)
	nemorelayapp.Register(registries.App)
}

func automation(registries *pluginsapp.Registries) {
	cronapp.Register(registries.App, registries.Views)
	webhooksapp.Register(registries.App)
	teamspipelineapp.Register(registries.App)
	loopsapp.Register(registries.App)
	kanbanapp.Register(registries.App)
	batchapp.Register(registries.App)
}

func extensions(registries *pluginsapp.Registries) {
	installedapp.Register(registries.Views)
	signinsapp.Register(registries.Connectors)
}

func companions(registries *pluginsapp.Registries) {
	petapp.Register(registries.App, registries.Views)
}
