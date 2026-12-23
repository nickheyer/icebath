//go:build linux

package doctor

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// platformTitle returns the heading for Linux or Android platform checks.
func platformTitle() string {
	if proc.Android() {
		return "Android"
	}
	return "Linux"
}

// sharedKind describes the filesystem with Linux statfs magic number magic when it lacks reliable SQLite locking, or returns "".
func sharedKind(magic uint32) string {
	switch magic {
	case 0x6969:
		return "network (NFS)"
	case 0x517b:
		return "network (SMB)"
	case 0xff534d42:
		return "network (CIFS)"
	case 0xfe534d42:
		return "network (SMB2)"
	case 0x00c36400:
		return "network (Ceph)"
	case 0x5346414f:
		return "network (AFS)"
	case 0x01021997:
		return "shared (9p, such as Windows drives under WSL and VM shared folders)"
	case 0x65735546:
		return "FUSE (such as sshfs or a folder shared into a VM)"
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

// Shared returns a description if path is on a network, 9p, or FUSE filesystem, or "" otherwise.
func Shared(path string) string {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil {
		return ""
	}
	return sharedKind(uint32(stat.Type))
}

// overlay is the Linux overlayfs statfs magic number.
const overlay = 0x794c7630

// layered reports whether path resides on an ephemeral container overlay filesystem.
func layered(path string) bool {
	var stat unix.Statfs_t
	return container() && unix.Statfs(path, &stat) == nil && uint32(stat.Type) == overlay
}

// containerGroups matches cgroup entries inside container runtimes.
var containerGroups = lazyRegexp(`docker|kubepods|containerd|libpod`)

// container reports whether this process is running inside a container.
func container() bool {
	if fsx.Exists("/.dockerenv") || fsx.Exists("/run/.containerenv") || os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	data, err := os.ReadFile("/proc/1/cgroup")
	return err == nil && containerGroups().Match(data)
}

// wsl reports whether Linux is running under Windows Subsystem for Linux.
func wsl() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" || fsx.Exists("/proc/sys/fs/binfmt_misc/WSLInterop") {
		return true
	}
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft")
}

// platform checks WSL filesystem placement, systemd user lingering, and Termux environment issues.
func platform(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	if wsl() {
		if dir := cfg.Dir(); strings.HasPrefix(filepath.ToSlash(dir), "/mnt/") {
			out = append(out, Finding{Status: Warn, Text: "Under WSL, the icebath folder is on a Windows drive", Detail: dir, Key: "wsl-drive",
				Fix: "Move the icebath folder to the Linux filesystem, such as ~/.config/icebath (via ICEBATH_HOME). Windows drives under " +
					"WSL are slow and can corrupt databases."})
		} else {
			out = append(out, Finding{Status: Good, Text: "Under WSL, the icebath folder is on the Linux filesystem", Detail: dir})
		}
	}
	if sup := install.Supervised(); sup.Kind == install.Systemd && sup.Scope == "user" {
		if who, err := user.Current(); err == nil && !fsx.Exists(filepath.Join("/var/lib/systemd/linger", who.Username)) {
			out = append(out, Finding{Status: Warn, Text: "icebath runs as " + sup.Said() + " and will stop on logout", Key: "linger",
				Fix: "Enable lingering so it stays running after logout: sudo loginctl enable-linger " + who.Username + "."})
		}
	}
	if proc.Termux() {
		out = append(out, termuxFindings()...)
	}
	return out, nil
}

// program returns the path to name on PATH, or "" if not found.
func program(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

// termuxFindings checks Termux:API, DNS configuration, background execution, and sandbox support on Android.
func termuxFindings() []Finding {
	var out []Finding
	if program("termux-open-url") == "" {
		out = append(out, Finding{Status: Note, Text: "Termux:API is not installed, so links and voice recording are unavailable",
			Key: "termux-api",
			Fix: "Install it with pkg install termux-api and install the Termux:API app from your app store."})
	}
	if resolv := filepath.Join(proc.TermuxPrefix(), "etc", "resolv.conf"); !fsx.IsFile(resolv) {
		out = append(out, Finding{Status: Warn, Text: "Termux has no DNS servers configured, so child processes cannot resolve hostnames",
			Detail: resolv, Key: "resolv", Fix: "Install them with pkg install resolv-conf."})
	}
	out = append(out, Finding{Status: Note, Text: "Android kills background Termux processes, including the icebath server", Key: "background",
		Fix: "Keep the phone awake for Termux with termux-wake-lock, and start the server at boot with Termux:Boot or termux-services."},
		Finding{Status: Note, Text: "Docker sandboxes do not run on Android", Key: "docker",
			Fix: "Run commands locally, over SSH on another host, or in a cloud sandbox such as Daytona, Modal, or Vercel."})
	return out
}
