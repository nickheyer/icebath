package setup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
)

// look checks Full Disk Access without a permission prompt because listing the TCC folder needs that grant and never asks for it.
func (diskAccess) look(_ context.Context, _ *config.Config, caller Caller) firstrun.Found {
	if !caller.Here {
		return firstrun.Found{Absent: true}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return firstrun.Found{Absent: true}
	}
	_, err = os.ReadDir(filepath.Join(home, "Library", "Application Support", "com.apple.TCC"))
	switch {
	case err == nil:
		return firstrun.Found{Done: true, Said: "icebath has Full Disk Access on this Mac, so folders open without permission prompts."}
	case errors.Is(err, fs.ErrPermission):
		return firstrun.Found{Said: "Each protected folder asks for permission separately. One Full Disk Access grant silences every " +
			"prompt: open System Settings, Privacy & Security, Full Disk Access, and enable the program that runs the icebath server. Or run " +
			`open "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles". The grant survives updates.`}
	}
	return firstrun.Found{Absent: true}
}
