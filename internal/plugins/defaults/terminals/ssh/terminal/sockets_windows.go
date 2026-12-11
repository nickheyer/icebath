package terminal

import (
	"os"
	"path/filepath"
)

// platformSocketDirs returns a folder under the per-user temporary folder; Windows OpenSSH has no Unix-socket ControlMaster, so no
// socket lives there and only the connection bookkeeping does.
func platformSocketDirs() []string {
	return []string{filepath.Join(os.TempDir(), "icebath-ssh")}
}

// ownedPrivate creates dir when missing; the per-user temporary folder already keeps other users out.
func ownedPrivate(dir string) error {
	return os.MkdirAll(dir, 0o700)
}
