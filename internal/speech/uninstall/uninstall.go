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

// The folder of the temporary folder recordings wait in until they are transcribed, which goes with the program
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := voice.Recordings()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Recordings of voice mode", Where: dir, Part: uninstall.Program, Paths: []string{dir}}}
}
