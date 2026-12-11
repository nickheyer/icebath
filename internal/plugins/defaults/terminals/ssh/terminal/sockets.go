package terminal

import (
	"os"
	"path/filepath"
	"slices"

	"github.com/rs/zerolog/log"
)

// socketDirMax is the longest folder that leaves room for "/<16 hex>.sock" plus the 17-byte suffix OpenSSH appends to its temporary
// ControlMaster listener, inside the 103 usable socket path bytes of macOS (Linux allows 107).
const socketDirMax = 103 - len("/0123456789abcdef.sock") - 17

// SocketDir returns the preferred folder for ssh ControlMaster sockets: the private runtime folder when the system provides one, else a
// per-user folder under the system temporary folder.
func SocketDir() string {
	return socketCandidates()[0]
}

// socketDir returns a folder for ControlMaster sockets that this user provably owns and nobody else can enter. The candidate names are
// predictable and their parents may be shared, so a candidate another user created first, or a planted symlink, is refused rather than
// adopted: a foreign folder would let its owner swap in a listener that sees every command. When every candidate is refused, a fresh
// private temporary folder keeps the backend working.
func socketDir() (string, error) {
	candidates := socketCandidates()
	for _, dir := range candidates {
		if multiplex && len(dir) > socketDirMax {
			continue
		}
		if err := ownedPrivate(dir); err != nil {
			log.Warn().Err(err).Str("folder", dir).Msg("SSH: not using this folder for shared connections")
			continue
		}
		return dir, nil
	}
	root := filepath.Dir(candidates[len(candidates)-1])
	return os.MkdirTemp(root, "icebath-ssh-")
}

// socketCandidates lists the socket folders to try, best first, without duplicates.
func socketCandidates() []string {
	var out []string
	for _, dir := range platformSocketDirs() {
		if dir != "" && !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	return out
}
