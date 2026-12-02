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

// Heading of the checks of what this operating system asks of icebath
const platformTitle = "macOS"

// Kinds of file system whose locks do not hold for SQLite across the machines that share them, by the name statfs answers
var sharedKinds = map[string]string{"nfs": "network (NFS)", "smbfs": "network (SMB)", "afpfs": "network (AFP)", "webdav": "network (WebDAV)",
	"macfuse": "FUSE (such as sshfs)", "osxfuse": "FUSE (such as sshfs)"}

// Kind of the file system of the path where databases are not safe, as a finding says it, empty for one of this computer
func Shared(path string) string {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil {
		return ""
	}
	return sharedKinds[unix.ByteSliceToString(stat.Fstypename[:])]
}

// macOS runs no containers of its own
func layered(string) bool {
	return false
}

// Whether the terminal icebath runs in has Full Disk Access, without which macOS asks about each protected folder the agent touches
func platform(context.Context, *config.Config) ([]Finding, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	_, err = os.ReadDir(filepath.Join(home, "Library", "Application Support", "com.apple.TCC"))
	switch {
	case err == nil:
		return []Finding{{Status: Good, Text: "The terminal has Full Disk Access, so macOS asks nothing folder by folder"}}, nil
	case errors.Is(err, fs.ErrPermission):
		return []Finding{{Status: Note, Text: "macOS asks before the agent reads each protected folder, such as Desktop or Downloads",
			Key: "full-disk-access", Fix: strings.Join([]string{"Grant the terminal app Full Disk Access in System Settings, Privacy & " +
				"Security, Full Disk Access, then start it again.", "open \"x-apple.systempreferences:com.apple.preference.security?" +
				"Privacy_AllFiles\" opens that page."}, " ")}}, nil
	}
	return nil, nil
}
