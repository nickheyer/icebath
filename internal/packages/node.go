package packages

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The one libatomic install this process tries, and what to tell the user when it could not
type attempt struct {
	tried  bool
	remedy string
}

var libatomicInstallers = map[string][]string{
	"apt-get": {"apt-get", "install", "-y", "libatomic1"},
	"dnf":     {"dnf", "install", "-y", "libatomic"},
	"yum":     {"yum", "install", "-y", "libatomic"},
	"zypper":  {"zypper", "--non-interactive", "install", "libatomic1"},
	"pacman":  {"pacman", "-S", "--needed", "--noconfirm", "gcc-libs"},
	"apk":     {"apk", "add", "libatomic"},
}

// Variables of this process the distribution's package manager downloads through besides those of the machine: its proxy
var libatomicVariables = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"}

// Official Linux Node needs libatomic.so.1: installs the distribution's package once, through sudo as it runs here, then checks again
func repairLibatomic(ctx context.Context, h *Packages, r Reporter, entry, target, reason string) (string, string) {
	if target != CurrentTarget() || !strings.HasPrefix(target, "linux") || !strings.Contains(reason, "libatomic.so.1") {
		return reason, ""
	}
	h.trying.Lock()
	if h.libatomic == nil {
		tried, remedy := installLibatomic(ctx, h, reporter(r))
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
		return retried, "The libatomic package is installed, but Node still cannot load libatomic.so.1. Check where the loader looks for libraries."
	}
	return retried, ""
}

// installLibatomic runs the distribution's libatomic install as root: directly when icebath runs as root, otherwise through the sudo
// runner set by Sudoing, which asks for the sudo password at a window where sudo needs a password. It returns whether the install ran and
// the command for the user to run. The package manager runs as a machine program outside any profile, found on the machine's search path,
// with only the machine's variables and the download proxy.
func installLibatomic(ctx context.Context, h *Packages, r Reporter) (bool, string) {
	machine := proc.Machine(libatomicVariables...)
	path := machine[pathKey(machine)]
	var install []string
	for _, manager := range packageManagers() {
		if Which(manager, path) != "" {
			install = libatomicInstallers[manager]
			break
		}
	}
	if install == nil {
		return false, "Node needs libatomic.so.1. Install your Linux distribution's package for it, then try again."
	}
	argv, stdin, shown := slices.Clone(install), "", strs.Quote(install...)
	if os.Geteuid() == 0 {
		r.Line(fmt.Sprintf("Node needs libatomic.so.1, so icebath runs %s...", shown), ToneDim)
	} else {
		sudo := Which("sudo", path)
		if sudo == "" {
			return false, fmt.Sprintf("Install the missing library as root with `%s`, then try again.", shown)
		}
		shown = strs.Quote(append([]string{"sudo"}, install...)...)
		r.Line(fmt.Sprintf("Node needs libatomic.so.1, so icebath runs %s, asking for the sudo password at your windows if sudo needs it...",
			shown), ToneDim)
		var err error
		if argv, stdin, err = h.sudo(ctx, append([]string{"sudo"}, install...)); err != nil {
			return false, strs.Full(err.Error()) + fmt.Sprintf(" Install the missing library with `%s`, then try again.", shown)
		}
		// The sudo of the machine's search path, which the install was found on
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

// Package managers to try for this distribution, all of them when it is not known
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

// Runs npm in a folder for at most fifteen minutes: nil when it worked, otherwise what went wrong with all it said kept in a log of the
// folder
func npmRun(ctx context.Context, runner *Runner, npm, dir, logs, verb string, args ...string) *InstallError {
	ctx, cancel := context.WithTimeout(ctx, 900*time.Second)
	defer cancel()
	cmd := runner.Command(ctx, npm, append([]string{verb}, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	said := strings.ToValidUTF8(output.String(), "�")
	if ctx.Err() == context.DeadlineExceeded {
		return &InstallError{Package: "npm", Cause: "It did not finish within 15 minutes.", Remedy: "none", Log: keepLog(logs, "npm-"+verb, said)}
	}
	exit, ok := errors.AsType[*exec.ExitError](err)
	if err != nil && !ok {
		return &InstallError{Package: "npm", Cause: "It could not run: " + err.Error(), Remedy: "none"}
	}
	if err == nil {
		return nil
	}
	return &InstallError{Package: "npm", Cause: fmt.Sprintf("It ended with exit code %d.", exit.ExitCode()), Remedy: "none", Log: keepLog(logs, "npm-"+verb, said)}
}

// File of the folders whose Node dependencies the profile's features installed with the package manager's npm
func (h *Packages) treesPath(cfg *config.Config) string {
	return filepath.Join(h.own(cfg.Profile()), "node-trees.json")
}

// Folders whose Node dependencies the profile's features installed with the package manager's npm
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

// Records a folder holding a package.json whose Node dependencies a feature of the profile installed with the package manager's npm, so an
// update of everything in the profile refreshes them. Under the record's lock, by every process of the machine
func (h *Packages) RecordTree(cfg *config.Config, dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	path := h.treesPath(cfg)
	release, err := lockDocument(path)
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
