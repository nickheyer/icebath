// The built-in memory: the memory tool over the notes of each profile and the tools of the outside services, how the chat shows the memory
// tool, the parts of the prompt about memory, what memory does around each turn, the reviews of a conversation for what to keep and /refine
package notes

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/tools"
)

func Register(registries *plugins.Registries) {
	auxiliary.Register(registries.Auxiliary, registries.Tools)
	reviews := runner.Register(registries.Runner, registries.Tools, registries.Sessions, registries.Provider, registries.Models)
	tools.Register(registries.Tools, registries.Memory, reviews)
	app.Register(registries.Views)
	prompt.Register(registries.Prompt, registries.Memory)
	hooks.Register(registries.Hooks, registries.Memory, registries.Sessions, registries.Runner, reviews)
	slash.Register(registries.Slash, registries.Memory, reviews)
}
