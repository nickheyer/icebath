//go:build !windows

package fsx

import (
	"errors"
	"fmt"
)

// Junction creates a Windows directory junction at at pointing to target. On non-Windows platforms it returns an error wrapping
// errors.ErrUnsupported.
func Junction(target, at string) error {
	return fmt.Errorf("junction %s: %w", at, errors.ErrUnsupported)
}

// LinkJunction creates a Windows directory junction representing a symlink target. Unsupported on non-Windows platforms.
func LinkJunction(target, text, at string) error {
	return fmt.Errorf("junction %s: %w", at, errors.ErrUnsupported)
}

// Joint reads the Windows directory junction at path. On non-Windows platforms it always returns false.
func Joint(path string) (folder, text string, ok bool) {
	return "", "", false
}

// Rejoin retargets Windows directory junctions under root after a directory move. On non-Windows platforms it is a no-op.
func Rejoin(root, was string) (int, error) {
	return 0, nil
}
