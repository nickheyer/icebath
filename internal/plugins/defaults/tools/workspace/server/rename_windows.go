package server

import (
	"errors"

	"golang.org/x/sys/windows"
)

// renameFresh moves path to destination, which Windows refuses atomically when destination exists.
func renameFresh(path, destination string) error {
	from, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return failure(codeInvalid, "")
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return failure(codeInvalid, "")
	}
	err = windows.MoveFileEx(from, to, 0)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return failure(codeTaken, "")
	}
	return hostCode(err)
}
