package defaults

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/contexts"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/delegation"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/pastes"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends"
)

func Register(registries *plugins.Registries) {
	agents.Register(registries)
	tools.Register(registries)
	terminals.Register(registries)
	modelproviders.Register(registries)
	transports.Register(registries)
	webbackends.Register(registries)
	sessions.Register(registries)
	importers.Register(registries)
	skills.Register(registries)
	contexts.Register(registries)
	secrets.Register(registries)
	egress.Register(registries)
	delegation.Register(registries)
	browsers.Register(registries)
	generators.Register(registries)
	speech.Register(registries)
	memory.Register(registries)
	hooks.Register(registries)
	automation.Register(registries)
	platforms.Register(registries)
	extensions.Register(registries)
	pastes.Register(registries)
	companions.Register(registries)
}
