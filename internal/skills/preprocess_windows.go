//go:build windows

package skills

import (
	"fmt"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// badFolder returns an inline-shell error marker if dir is not an existing directory.
func badFolder(dir string) string {
	if fsx.IsDir(dir) {
		return ""
	}
	return fmt.Sprintf("[inline-shell error: %s: %s]", windows.ERROR_DIRECTORY.Error(), dir)
}
