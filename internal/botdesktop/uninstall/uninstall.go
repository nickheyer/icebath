package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// The files the screens of the profiles keep outside their folders, which go with the program; the screens themselves stop with what
// icebath runs for each profile
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, path := range botdesktop.Shared() {
		if fsx.Lexists(path) {
			out = append(out, uninstall.Leftover{Title: "Lock of the agent desktop screens", Where: path, Part: uninstall.Program,
				Paths: []string{path}})
		}
	}
	return out
}
