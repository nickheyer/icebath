package logx

import (
	"path/filepath"
	"runtime/debug"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Crashes configures the Go runtime to write fatal errors and unrecovered panics to path (in addition to stderr), rotating the file first
// if it exceeds size.
func Crashes(path string, size int64, keep int) error {
	if err := folders(filepath.Dir(path), filepath.Dir(filepath.Dir(path))); err != nil {
		return err
	}
	// An earlier instance or sibling process may still keep the crash log file open.
	if err := Trim(path, size, keep, true); err != nil {
		return err
	}
	made := !fsx.Lexists(path)
	f, err := openAppend(path)
	if err != nil {
		return err
	}
	// debug.SetCrashOutput duplicates the file descriptor.
	defer f.Close()
	if made {
		Adopt(path)
	}
	return debug.SetCrashOutput(f, debug.CrashOptions{})
}
