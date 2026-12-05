package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the folder in the temporary folder where voice recordings wait to be transcribed, which is removed with the program.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := voice.Recordings()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Voice recording folder", Where: dir, Part: uninstall.Program, Paths: []string{dir}}}
}
