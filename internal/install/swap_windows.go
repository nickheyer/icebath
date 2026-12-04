//go:build windows

package install

import (
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

// Renames the program aside, which Windows allows of a running program though it refuses to write over it, then the staged program into
// its name, each rename written through to the disk. The program is put back when the staged one can't follow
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

// Renames a file over another, written through to the disk before it returns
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
