package logx

import (
	"path/filepath"
	"runtime/debug"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Has the Go runtime write what it says as the process dies, a fatal error or a panic nothing recovered with the stacks of its goroutines,
// to the end of the file at the path as well as to the terminal's error stream: the file turned over first once it holds more than size
// bytes, with keep older ones kept, and made as log files are
func Crashes(path string, size int64, keep int) error {
	if err := folders(filepath.Dir(path), filepath.Dir(filepath.Dir(path))); err != nil {
		return err
	}
	if err := Trim(path, size, keep); err != nil {
		return err
	}
	made := !fsx.Lexists(path)
	f, err := openAppend(path)
	if err != nil {
		return err
	}
	// The runtime keeps a copy of its own
	defer f.Close()
	if made {
		Adopt(path)
	}
	return debug.SetCrashOutput(f, debug.CrashOptions{})
}
