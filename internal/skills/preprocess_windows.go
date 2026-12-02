//go:build windows

package skills

import (
	"fmt"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Marker for a working folder a snippet can't start in, none when it can
func badFolder(dir string) string {
	if fsx.IsDir(dir) {
		return ""
	}
	return fmt.Sprintf("[inline-shell error: %s: %s]", windows.ERROR_DIRECTORY.Error(), dir)
}
