//go:build linux

package doctor

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Heading of the checks of what this operating system asks of icebath: Android for a build of it or a run in Termux, otherwise Linux
var platformTitle = func() string {
	if proc.Android() {
		return "Android"
	}
	return "Linux"
}()

// Kinds of file system whose locks do not hold for SQLite across the machines or the machine and the VM that share them, by the magic
// number statfs answers
var sharedKinds = map[uint32]string{
	0x6969:     "network (NFS)",
	0x517b:     "network (SMB)",
	0xff534d42: "network (CIFS)",
	0xfe534d42: "network (SMB2)",
	0x00c36400: "network (Ceph)",
	0x5346414f: "network (AFS)",
	0x01021997: "shared (9p, such as Windows drives under WSL and VM shared folders)",
	0x65735546: "FUSE (such as sshfs or a folder shared into a VM)",
}

// Kind of the file system of the path where databases are not safe, as a finding says it, empty for one of this computer
func Shared(path string) string {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil {
		return ""
	}
	return sharedKinds[uint32(stat.Type)]
}

// Magic number of the overlay file system a container's own files are on
const overlay = 0x794c7630

// Whether the path is inside the files of a container itself, which go when the container is made again
func layered(path string) bool {
	var stat unix.Statfs_t
	return container() && unix.Statfs(path, &stat) == nil && uint32(stat.Type) == overlay
}

// What the groups of the first process name in a container
var containerGroups = regexp.MustCompile(`docker|kubepods|containerd|libpod`)

// Whether this process runs in a container
func container() bool {
	if fsx.Exists("/.dockerenv") || fsx.Exists("/run/.containerenv") || os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	data, err := os.ReadFile("/proc/1/cgroup")
	return err == nil && containerGroups.Match(data)
}

// Whether this Linux runs under WSL on Windows
func wsl() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" || fsx.Exists("/proc/sys/fs/binfmt_misc/WSLInterop") {
		return true
	}
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft")
}

// What WSL and Termux ask of icebath: the icebath folder on a disk of Linux under WSL, and what does not run on Termux
func platform(_ context.Context, cfg *config.Config) ([]Finding, error) {
	var out []Finding
	if wsl() {
		if dir := cfg.Dir(); strings.HasPrefix(filepath.ToSlash(dir), "/mnt/") {
			out = append(out, Finding{Status: Warn, Text: "Under WSL the icebath folder is on a Windows drive", Detail: dir, Key: "wsl-drive",
				Fix: "Keep the icebath folder on the Linux file system, such as ~/.config/icebath (set ICEBATH_HOME). Files on a Windows drive " +
					"are slow there and their databases can be damaged."})
		} else {
			out = append(out, Finding{Status: Good, Text: "Under WSL the icebath folder is on the Linux file system", Detail: dir})
		}
	}
	if sup := install.Supervised(); sup.Kind == install.Systemd && sup.Scope == "user" {
		if who, err := user.Current(); err == nil && !fsx.Exists(filepath.Join("/var/lib/systemd/linger", who.Username)) {
			out = append(out, Finding{Status: Warn, Text: "icebath runs as " + sup.Said() + ", which stops when you log out", Key: "linger",
				Fix: "Let it run while you are logged out: sudo loginctl enable-linger " + who.Username + "."})
		}
	}
	if proc.Termux() {
		out = append(out, termuxFindings()...)
	}
	return out, nil
}

// What Termux asks of icebath: its API for links and the microphone, the name servers its programs read, the background Android stops,
// and the sandboxes Android can't run
func termuxFindings() []Finding {
	var out []Finding
	if Program("termux-open-url") == "" {
		out = append(out, Finding{Status: Note, Text: "Termux:API is not installed, so links do not open in the phone's browser and voice " +
			"does not record", Key: "termux-api",
			Fix: "Install it with pkg install termux-api, and the Termux:API app from the store you installed Termux from."})
	}
	if resolv := filepath.Join(proc.TermuxPrefix(), "etc", "resolv.conf"); !fsx.IsFile(resolv) {
		out = append(out, Finding{Status: Warn, Text: "Termux has no name servers configured, so programs started by icebath can't resolve hosts",
			Detail: resolv, Key: "resolv", Fix: "Install them with pkg install resolv-conf."})
	}
	out = append(out, Finding{Status: Note, Text: "Android stops what runs in Termux in the background, the icebath server too", Key: "background",
		Fix: "Keep the phone awake for Termux with termux-wake-lock, and start the server at boot with Termux:Boot or as a service of " +
			"termux-services."},
		Finding{Status: Note, Text: "Docker sandboxes do not run on Android", Key: "docker",
			Fix: "Run commands on this phone, over SSH on another computer, or in a sandbox in the cloud such as Daytona, Modal or Vercel."})
	return out
}
