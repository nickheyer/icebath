//go:build darwin

package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// platformTitle is the section heading for macOS-specific checks.
const platformTitle = "macOS"

// sharedKinds maps statfs filesystem types that lack reliable cross-host SQLite locking.
var sharedKinds = map[string]string{"nfs": "network (NFS)", "smbfs": "network (SMB)", "afpfs": "network (AFP)", "webdav": "network (WebDAV)",
	"macfuse": "FUSE (such as sshfs)", "osxfuse": "FUSE (such as sshfs)"}

// Shared returns a description if path is on a network or FUSE filesystem, or "" otherwise.
func Shared(path string) string {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil {
		return ""
	}
	return sharedKinds[unix.ByteSliceToString(stat.Fstypename[:])]
}

// layered is always false on macOS.
func layered(string) bool {
	return false
}

// platform checks whether the terminal has macOS Full Disk Access.
func platform(context.Context, *config.Config) ([]Finding, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	_, err = os.ReadDir(filepath.Join(home, "Library", "Application Support", "com.apple.TCC"))
	switch {
	case err == nil:
		return []Finding{{Status: Good, Text: "Terminal has Full Disk Access"}}, nil
	case errors.Is(err, fs.ErrPermission):
		return []Finding{{Status: Note, Text: "macOS prompts before accessing protected folders such as Desktop or Downloads",
			Key: "full-disk-access", Fix: strings.Join([]string{"Grant the terminal app Full Disk Access in System Settings > Privacy & " +
				"Security > Full Disk Access, then restart it.", "Run open \"x-apple.systempreferences:com.apple.preference.security?" +
				"Privacy_AllFiles\" to open that pane."}, " ")}}, nil
	}
	return nil, nil
}
