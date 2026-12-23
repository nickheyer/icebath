package server

import (
	"context"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Pickers lists the shells of the server's computer, where a line typed after ! runs, for the setting that chooses one. The list is the
// server's whatever computer the client runs on.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: terminalconfig.PickShell, Custom: true, Search: true, Choices: pickShells}}
}

// pickShells lists each interactive shell of the server's computer by name with its path, after the choice of the login shell.
func pickShells(context.Context, *config.Config, config.PickerQuery) (config.PickerResult, error) {
	result := config.PickerResult{Options: []config.PickerOption{{Value: "", Title: "Login shell",
		About: "The login shell, or the command interpreter on Windows"}}}
	for _, path := range proc.Shells() {
		result.Options = append(result.Options, config.PickerOption{Value: path, Title: filepath.Base(path), About: path})
	}
	return result, nil
}
