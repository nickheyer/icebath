package tools

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/clarify"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/codeexec"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/generate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/messaging"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/sessionsearch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/todo"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/toolsets"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/tts"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/workspace"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/worktrees"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/xsearch"
)

func Register(registries *plugins.Registries) {
	terminal.Register(registries)
	lsp.Register(registries)
	files.Register(registries)
	clarify.Register(registries)
	vision.Register(registries)
	todo.Register(registries)
	web.Register(registries)
	xsearch.Register(registries)
	spotify.Register(registries)
	sessionsearch.Register(registries)
	mcp.Register(registries)
	checkpoints.Register(registries)
	projects.Register(registries)
	worktrees.Register(registries)
	codeexec.Register(registries)
	computeruse.Register(registries)
	browser.Register(registries)
	googlemeet.Register(registries)
	camofox.Register(registries)
	verify.Register(registries)
	generate.Register(registries)
	tts.Register(registries)
	messaging.Register(registries)
	workspace.Register(registries)
	toolsets.Register(registries)
}
