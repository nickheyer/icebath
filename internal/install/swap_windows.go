//go:build windows

package install

import (
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

// replace backs up the running binary and renames staged into place with write-through, rolling back on failure.
func replace(staged, program string) (string, error) {
	if _, err := os.Lstat(program); os.IsNotExist(err) {
		return "", move(staged, program)
	}
	aside := program + asideMark + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := move(program, aside); err != nil {
		return "", err
	}
	if err := move(staged, program); err != nil {
		if back := move(aside, program); back != nil {
			return aside, err
		}
		return "", err
	}
	return aside, nil
}

// move atomically renames from to to with MOVEFILE_WRITE_THROUGH.
func move(from, to string) error {
	src, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(src, dst, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}
