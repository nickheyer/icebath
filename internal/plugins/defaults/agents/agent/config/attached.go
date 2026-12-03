package config

import (
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/install"
)

// Folder of the images a session attaches that no file of the person's holds, images pasted from the clipboard and pages rendered from PDFs,
// kept for the labels of the prompt that name them: under the cache every icebath of this user shares, each removed a week after it came
func Attached() string {
	return filepath.Join(install.Cache(), "attached")
}
