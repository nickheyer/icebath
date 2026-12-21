package server

import (
	"context"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Pickers lists the shells of the server's computer. A terminal window runs its shell on the client's computer, so a client on
// another computer lists its own shells and uses this list only when it runs beside the server.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: terminalconfig.PickShell, Custom: true, Search: true, Local: true, Choices: pickShells}}
}

// pickShells lists each interactive shell by name with its path.
func pickShells(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	for _, path := range proc.Shells() {
		result.Options = append(result.Options, config.PickerOption{Value: path, Title: filepath.Base(path), About: path})
	}
	return result, nil
}
