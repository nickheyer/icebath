//go:build darwin

package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// platformTitle returns the section heading for macOS-specific checks.
func platformTitle() string { return "macOS" }

// sharedKind describes the statfs filesystem type kind when it lacks reliable cross-host SQLite locking, or returns "".
func sharedKind(kind string) string {
	switch kind {
	case "nfs":
		return "network (NFS)"
	case "smbfs":
		return "network (SMB)"
	case "afpfs":
		return "network (AFP)"
	case "webdav":
		return "network (WebDAV)"
	case "macfuse", "osxfuse":
		return "FUSE (such as sshfs)"
	}
	return ""
}

// volumeID returns a stable identifier for the mounted filesystem hosting path.
func volumeID(path string) string {
	resolved := fsx.Resolved(path)
	var st unix.Stat_t
	if unix.Stat(resolved, &st) == nil {
		return "dev:" + strconv.FormatUint(uint64(st.Dev), 10)
	}
	var stat unix.Statfs_t
	if unix.Statfs(resolved, &stat) == nil && (stat.Fsid.Val[0] != 0 || stat.Fsid.Val[1] != 0) {
		return "fsid:" + strconv.FormatInt(int64(stat.Fsid.Val[0]), 10) + ":" + strconv.FormatInt(int64(stat.Fsid.Val[1]), 10)
	}
	return ""
}

// Shared returns a description if path is on a network or FUSE filesystem, or "" otherwise.
func Shared(path string) string {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil {
		return ""
	}
	return sharedKind(unix.ByteSliceToString(stat.Fstypename[:]))
}

// layered is always false on macOS.
func layered(string) bool {
	return false
}

// platform checks whether the terminal has macOS Full Disk Access and whether permission grants survive updates of this binary.
func platform(ctx context.Context, _ *config.Config) ([]Finding, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	var out []Finding
	_, err = os.ReadDir(filepath.Join(home, "Library", "Application Support", "com.apple.TCC"))
	switch {
	case err == nil:
		out = append(out, Finding{Status: Good, Text: "Terminal has Full Disk Access"})
	case errors.Is(err, fs.ErrPermission):
		out = append(out, Finding{Status: Note, Text: "macOS prompts before accessing protected folders such as Desktop or Downloads",
			Key: "full-disk-access", Fix: strings.Join([]string{"Grant the terminal app Full Disk Access in System Settings > Privacy & " +
				"Security > Full Disk Access, then restart it.", "Run open \"x-apple.systempreferences:com.apple.preference.security?" +
				"Privacy_AllFiles\" to open that pane."}, " ")})
	}
	return append(out, signing(ctx)...), nil
}

// signingWait bounds the codesign call so a hung codesign never holds up the report.
const signingWait = 15 * time.Second

// signing reports whether macOS privacy grants (Screen Recording, Accessibility) made to this binary survive an update. macOS keys a
// grant to the binary's designated requirement: an ad hoc signature pins the exact build hash, so every update silently voids the
// grants while System Settings still shows them on. Grants matter most for a server launchd runs, which macOS treats as the app
// asking; a binary started from a terminal asks through the terminal app.
func signing(ctx context.Context) []Finding {
	program, err := os.Executable()
	if err != nil {
		return nil
	}
	program, _ = filepath.EvalSymlinks(program)
	bounded, cancel := context.WithTimeout(ctx, signingWait)
	defer cancel()
	said, err := proc.Helper(bounded, nil, "codesign", "-d", "--requirements", "-", program).CombinedOutput()
	requirement := strings.ToLower(string(said))
	unsigned := strings.Contains(requirement, "not signed at all")
	if err != nil && !unsigned {
		return []Finding{{Status: Warn, Text: "Could not read the code signature of icebath, so whether permission grants survive updates " +
			"is unknown", Detail: strs.Line(strings.TrimSpace(string(said))), Key: "signing",
			Fix: "Check that codesign runs, which comes with the Xcode command line tools (xcode-select --install), then run this " +
				"check again."}}
	}
	if !unsigned && !strings.Contains(requirement, "cdhash") {
		detail := "Identifier signature, so grants survive updates"
		if strings.Contains(requirement, "certificate") {
			detail = "Certificate signature, so grants survive updates"
		}
		return []Finding{{Status: Good, Text: "macOS permission grants survive updates", Detail: detail, Key: "signing"},
			{Status: Note, Text: "A permission that shows on but keeps asking holds a grant made to an older build", Key: "stale-grant",
				Fix: "Run tccutil reset ScreenCapture (and Accessibility) for the app that asks, turn the permission on again in " +
					"System Settings > Privacy & Security, then restart icebath."}}
	}
	status := Note
	if install.Supervised().Kind == install.Launchd {
		status = Warn
	}
	return []Finding{{Status: status, Text: "macOS permission grants reset after every update of this build", Key: "signing",
		Detail: "This binary is signed ad hoc, so macOS ties grants to this exact build",
		Fix: "Install a signed release with " + install.Installer() + " so Screen Recording and Accessibility grants survive " +
			"updates, or grant them again in System Settings > Privacy & Security after each update."}}
}
