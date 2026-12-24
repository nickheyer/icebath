package packages

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// attempt records the outcome of the single libatomic installation attempt per process.
type attempt struct {
	tried  bool
	remedy string
}

var libatomicInstallers = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"apt-get": {"apt-get", "install", "-y", "libatomic1"},
		"dnf":     {"dnf", "install", "-y", "libatomic"},
		"yum":     {"yum", "install", "-y", "libatomic"},
		"zypper":  {"zypper", "--non-interactive", "install", "libatomic1"},
		"pacman":  {"pacman", "-S", "--needed", "--noconfirm", "gcc-libs"},
		"apk":     {"apk", "add", "libatomic"},
	}
})

// Proxy environment variables forwarded to the distribution package manager.
var libatomicVariables = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"}

// repairLibatomic installs the system libatomic package once on Linux when Node fails to load libatomic.so.1. A sudo password prompt it
// needs goes to the profile in cfg.
func repairLibatomic(ctx context.Context, h *Packages, cfg *config.Config, r Reporter, entry, target, reason string) (string, string) {
	if target != CurrentTarget() || !strings.HasPrefix(target, "linux") || !strings.Contains(reason, "libatomic.so.1") {
		return reason, ""
	}
	h.trying.Lock()
	if h.libatomic == nil {
		tried, remedy := installLibatomic(ctx, h, cfg, reporter(r))
		h.libatomic = &attempt{tried: tried, remedy: remedy}
	}
	outcome := *h.libatomic
	h.trying.Unlock()
	if !outcome.tried {
		return reason, outcome.remedy
	}
	p, err := h.Package(Node)
	if err != nil {
		return reason, outcome.remedy
	}
	retried := h.verify(p, entry, target)
	if strings.Contains(retried, "libatomic.so.1") {
		return retried, "libatomic is installed, but Node still cannot load libatomic.so.1. Check the dynamic linker library path."
	}
	return retried, ""
}

// installLibatomic installs the distribution's libatomic package as root or via Sudoing for the profile in cfg, returning whether it ran
// and a manual command.
func installLibatomic(ctx context.Context, h *Packages, cfg *config.Config, r Reporter) (bool, string) {
	machine := proc.Machine(libatomicVariables...)
	path := machine[pathKey(machine)]
	var install []string
	installers := libatomicInstallers()
	for _, manager := range packageManagers() {
		if Which(manager, path) != "" {
			install = installers[manager]
			break
		}
	}
	if install == nil {
		return false, "Node requires libatomic.so.1. Install your Linux distribution's libatomic package and try again."
	}
	argv, stdin, shown := slices.Clone(install), "", strs.Quote(install...)
	if os.Geteuid() == 0 {
		r.Line(fmt.Sprintf("Node requires libatomic.so.1; running %s...", shown), ToneDetail)
	} else {
		sudo := Which("sudo", path)
		if sudo == "" {
			return false, fmt.Sprintf("Install the missing library as root with `%s`, then try again.", shown)
		}
		shown = strs.Quote(append([]string{"sudo"}, install...)...)
		r.Line(fmt.Sprintf("Node requires libatomic.so.1; running %s (enter sudo password if prompted)...",
			shown), ToneDetail)
		var err error
		if argv, stdin, err = h.sudo(ctx, cfg, append([]string{"sudo"}, install...)); err != nil {
			return false, strs.Full(err.Error()) + fmt.Sprintf(" Install the missing library with `%s`, then try again.", shown)
		}
		// Resolve sudo from the machine PATH found earlier.
		if argv[0] == "sudo" {
			argv[0] = sudo
		}
	}
	remedy := fmt.Sprintf("Install the missing library with `%s`, then try again.", shown)
	attempt := func(args []string) bool {
		out, err := run(ctx, command{argv: args, env: machine, timeout: 300 * time.Second, stdin: stdin})
		return err == nil && out.code == 0
	}
	if attempt(argv) {
		return true, remedy
	}
	if install[0] != "apt-get" {
		return false, remedy
	}
	prefix := argv[:len(argv)-len(install)]
	return attempt(append(slices.Clone(prefix), "apt-get", "update", "-qq")) && attempt(argv), remedy
}

// packageManagers returns candidate system package managers for the detected Linux distribution.
func packageManagers() []string {
	tokens := map[string]bool{}
	for _, path := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			key, value, ok := strings.Cut(scanner.Text(), "=")
			if ok && (key == "ID" || key == "ID_LIKE") {
				for _, t := range strings.Fields(strings.ReplaceAll(strings.ToLower(strings.Trim(value, `"'`)), ",", " ")) {
					tokens[t] = true
				}
			}
		}
		break
	}
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return tokens[n] })
	}
	switch {
	case has("debian", "ubuntu", "linuxmint", "pop", "raspbian", "kali", "elementary"):
		return []string{"apt-get"}
	case has("rhel", "fedora", "centos", "rocky", "almalinux", "ol", "oracle", "amzn"):
		return []string{"dnf", "yum"}
	}
	for t := range tokens {
		if strings.Contains(t, "suse") || strings.HasPrefix(t, "sles") {
			return []string{"zypper"}
		}
	}
	switch {
	case has("arch", "manjaro", "endeavouros", "garuda", "artix"):
		return []string{"pacman"}
	case tokens["alpine"]:
		return []string{"apk"}
	}
	return []string{"dnf", "yum", "apt-get", "zypper", "pacman", "apk"}
}

// treesPath returns the path to node-trees.json for the active profile.
func (h *Packages) treesPath(cfg *config.Config) string {
	return filepath.Join(h.own(cfg.Profile()), "node-trees.json")
}

// trees returns tracked Node project directories for the active profile.
func (h *Packages) trees(cfg *config.Config) []string {
	data, err := os.ReadFile(h.treesPath(cfg))
	if err != nil {
		return nil
	}
	var doc struct {
		Trees []string `json:"trees"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	return doc.Trees
}

// RecordTree adds dir to the active profile's tracked Node project directories under a file lock.
func (h *Packages) RecordTree(cfg *config.Config, dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	path := h.treesPath(cfg)
	// Every holder of this lock keeps it only while it reads and writes the file, so the wait is short.
	release, err := lockDocument(context.Background(), path)
	if err != nil {
		return err
	}
	defer release()
	trees := map[string]bool{abs: true}
	for _, tree := range h.trees(cfg) {
		if fsx.IsFile(filepath.Join(tree, "package.json")) {
			trees[tree] = true
		}
	}
	return writeJSON(path, map[string]any{"trees": slices.Sorted(maps.Keys(trees))})
}
