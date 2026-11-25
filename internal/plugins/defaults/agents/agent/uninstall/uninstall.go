package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/internal/config"
	agentconfig "github.com/nickheyer/icebath/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/internal/uninstall"
	"github.com/nickheyer/icebath/pkg/fsx"
)

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// The folder of the images chats attached that no file of the person's held, images pasted from the clipboard and pages rendered from
// PDFs, under the cache every icebath of this user shares: it goes with the program
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := agentconfig.Attached()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Images attached to chats", Where: dir, Part: uninstall.Program, Paths: []string{dir}}}
}
