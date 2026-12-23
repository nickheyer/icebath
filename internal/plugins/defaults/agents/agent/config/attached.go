package config

import (
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/install"
)

// Attached returns the shared cache folder for session attachments not backed by user files (clipboard images, rendered PDF pages),
// retained for one week.
func Attached() string {
	return filepath.Join(install.Cache(), "attached")
}
