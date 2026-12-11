package install

import (
	"bufio"
	"cmp"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Patterns for distro package epochs and release suffixes.
var (
	debianEpoch    = regexp.MustCompile(`^[0-9]+:`)
	packageRelease = regexp.MustCompile(`-(r?[0-9]+)$`)
)

// system inspects the OS package database (or Termux) for the package owning this binary.
func (i Install) system() Held {
	name := i.Package
	termux := proc.Termux()
	h := Held{Folder: filepath.Dir(i.Program), Command: command(i.Program), Machine: !termux}
	root := proc.TermuxPrefix()
	var version string
	var found bool
	switch i.Method {
	case Deb:
		name = cmp.Or(name, "icebath")
		h.By, h.Repair = "dpkg", "Reinstall with sudo apt install --reinstall "+name+"."
		version, found = queried("dpkg-query", "-W", "-f=${Version}", name)
		if records, _ := filepath.Glob(filepath.Join(root, "/var/lib/dpkg/info", name+"*.list")); len(records) > 0 {
			h.Record = records[0]
		}
	case RPM:
		name = cmp.Or(name, "icebath")
		h.By, h.Repair = "rpm", "Reinstall with sudo dnf reinstall "+name+"."
		version, found = queried("rpm", "-q", "--qf", "%{VERSION}", name)
		h.Record = "/var/lib/rpm"
	case Pacman:
		name = cmp.Or(name, "icebath-bin")
		h.By, h.Repair = "pacman", "Reinstall with sudo pacman -S "+name+"."
		var line string
		if line, found = queried("pacman", "-Q", name); found {
			if fields := strings.Fields(line); len(fields) == 2 {
				version = fields[1]
				h.Record = filepath.Join(root, "/var/lib/pacman/local", name+"-"+version)
			}
		}
	case APK:
		name = cmp.Or(name, "icebath")
		h.By, h.Repair = "apk", "Reinstall with sudo apk fix --reinstall "+name+"."
		h.Record = "/lib/apk/db/installed"
		version, found = alpineVersion(h.Record, name)
	}
	if termux {
		h.By, h.Repair = "Termux", "Reinstall with pkg reinstall "+name+"."
	}
	h.Version = debianEpoch.ReplaceAllString(packageRelease.ReplaceAllString(strings.TrimSpace(version), ""), "")
	h.Lost = !found || h.Version == ""
	return h
}

// queried runs a package manager query command and returns its trimmed first output line.
func queried(argv ...string) (string, bool) {
	if _, err := exec.LookPath(argv[0]); err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), ownerWait)
	defer cancel()
	out, err := proc.Helper(ctx, nil, argv...).Output()
	if err != nil {
		return "", false
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(first), strings.TrimSpace(first) != ""
}

// alpineVersion reads the installed version of name from Alpine's package database.
func alpineVersion(db, name string) (string, bool) {
	f, err := os.Open(db)
	if err != nil {
		return "", false
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	ours := false
	for lines.Scan() {
		line := lines.Text()
		switch {
		case line == "":
			ours = false
		case line == "P:"+name:
			ours = true
		case ours && strings.HasPrefix(line, "V:"):
			return strings.TrimPrefix(line, "V:"), true
		}
	}
	if err := lines.Err(); err != nil {
		log.Debug().Err(err).Str("database", db).Msg("Failed to read the package database to its end")
	}
	return "", false
}
