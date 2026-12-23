package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Link describes an installed program command symlinked or shimmed into a PATH directory.
type Link struct {
	// Command name, owning package, and target executable path.
	Name    string `json:"name"`
	Package string `json:"package"`
	Target  string `json:"target"`
	// Target bin directory containing the link.
	Folder string `json:"folder"`
}

// Path returns the filesystem path of the symlink or Windows .cmd shim.
func (l Link) Path() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(l.Folder, l.Name+".cmd")
	}
	return filepath.Join(l.Folder, l.Name)
}

// shimMark identifies Windows .cmd shims created by icebath.
const shimMark = "@rem icebath"

// shim returns the Windows batch wrapper content that invokes target.
func shim(target string) string {
	return shimMark + "\r\n@\"" + target + "\" %*\r\n"
}

// linking stores the latest link upkeep error messages.
type linking struct {
	mu      sync.Mutex
	trouble []string
}

// Linking reports whether program commands should be linked onto PATH.
func (h *Packages) Linking() bool {
	return InImage() || h.config.GetBool(packagesconfig.LinkPrograms)
}

// LinkFolder returns the target bin directory for linked program commands (system-wide when writable, otherwise user-local).
func LinkFolder() string {
	if runtime.GOOS != "windows" && (InImage() || installation().System()) {
		if system := install.Bin(true); writable(system) {
			return system
		}
	}
	return install.Bin(false)
}

// writable reports whether the current process can create files in dir.
func writable(dir string) bool {
	probe, err := os.CreateTemp(dir, ".icebath-probe-")
	if err != nil {
		return false
	}
	probe.Close()
	os.Remove(probe.Name())
	return true
}

// linksPath returns the path to links.json.
func (h *Packages) linksPath() string {
	return filepath.Join(h.stateDir(), "links.json")
}

// Links returns the currently recorded program links from links.json.
func (h *Packages) Links() []Link {
	data, err := os.ReadFile(h.linksPath())
	if err != nil {
		return nil
	}
	var links []Link
	if json.Unmarshal(data, &links) != nil {
		return nil
	}
	return slices.DeleteFunc(links, func(l Link) bool { return l.Name == "" || l.Folder == "" || l.Target == "" })
}

// keepLinks writes the current set of links to links.json.
func (h *Packages) keepLinks(links []Link) error {
	data, err := json.MarshalIndent(links, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(h.linksPath(), data, 0o600)
}

// linkable builds desired Links for all installed packages and returns any missing-binary error messages.
func (h *Packages) linkable(folder string) ([]Link, []string) {
	target := CurrentTarget()
	l := h.lock()
	var links []Link
	var problems []string
	for _, name := range h.Names() {
		p, err := h.Package(name)
		if err != nil || len(p.Linked) == 0 || p.Missing(target) != "" {
			continue
		}
		loc, err := h.located(p, l, target, locating{outdated: true})
		if err != nil || loc == nil {
			if why := h.Lost(name); why != "" {
				problems = append(problems, why)
			}
			continue
		}
		path := strings.Join(loc.facts.env(p.Name, loc.store.root).Path, string(os.PathListSeparator))
		if path == "" {
			path = filepath.Dir(p.binary(loc.entry(p.Name), target))
		}
		found := 0
		for _, command := range p.Linked {
			if program := Which(command, path); program != "" {
				links = append(links, Link{Name: command, Package: name, Target: program, Folder: folder})
				found++
			}
		}
		if found == 0 {
			problems = append(problems, fmt.Sprintf("%s is installed, but none of %s was found.", name, strs.Or(p.Linked)))
		}
	}
	return links, problems
}

// ours reports whether path is an existing link or Windows shim managed by icebath.
func (h *Packages) ours(path string, kept []Link) bool {
	if slices.ContainsFunc(kept, func(l Link) bool { return l.Path() == path }) {
		return true
	}
	if runtime.GOOS == "windows" {
		data, err := os.ReadFile(path)
		return err == nil && strings.HasPrefix(string(data), shimMark)
	}
	to, err := os.Readlink(path)
	return err == nil && fsx.Within(to, h.storeRoot())
}

// link creates or updates l unless an unmanaged file occupies the destination.
func (h *Packages) link(l Link, kept []Link) (bool, string) {
	path := l.Path()
	if runtime.GOOS == "windows" {
		if data, err := os.ReadFile(path); err == nil {
			if string(data) == shim(l.Target) {
				return true, ""
			}
			if !h.ours(path, kept) {
				return false, path + " already exists (not managed by icebath), skipping " + l.Name + " link."
			}
		}
		if err := fsx.Write(path, []byte(shim(l.Target)), 0o755); err != nil {
			return false, "Failed to link " + l.Name + " into " + l.Folder + ": " + err.Error()
		}
		return true, ""
	}
	if to, err := os.Readlink(path); err == nil && to == l.Target {
		return true, ""
	}
	if fsx.Lexists(path) && !h.ours(path, kept) {
		return false, path + " already exists (not managed by icebath), skipping " + l.Name + " link."
	}
	if err := os.MkdirAll(l.Folder, 0o755); err != nil {
		return false, "Failed to link " + l.Name + " into " + l.Folder + ": " + err.Error()
	}
	// Create a temporary symlink and rename atomically so the command stays available.
	staged := path + ".icebath-" + strs.Random(6)
	if err := os.Symlink(l.Target, staged); err != nil {
		return false, "Failed to link " + l.Name + " into " + l.Folder + ": " + err.Error()
	}
	if err := os.Rename(staged, path); err != nil {
		os.Remove(staged)
		return false, "Failed to link " + l.Name + " into " + l.Folder + ": " + err.Error()
	}
	return true, ""
}

// unlink removes l if it exists and is managed by icebath.
func (h *Packages) unlink(l Link, kept []Link) error {
	path := l.Path()
	if !fsx.Lexists(path) || !h.ours(path, kept) {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Upkeep installs image-carried packages (when in an image), reconciles PATH links, and records any errors for Trouble.
func (h *Packages) Upkeep(ctx context.Context) []string {
	var problems []string
	if InImage() {
		problems = append(problems, h.installCarried(ctx)...)
	}
	release, free, err := fsx.TryLock(h.linksPath() + ".lock")
	if err != nil || !free {
		// Another icebath process is currently updating links.
		h.setTrouble(problems)
		return h.Trouble()
	}
	defer release()
	kept := h.Links()
	var wanted []Link
	if h.Linking() {
		var lacking []string
		wanted, lacking = h.linkable(LinkFolder())
		problems = append(problems, lacking...)
	}
	var made []Link
	for _, l := range wanted {
		// Preserve existing valid links even if they live in another directory (such as system-wide links created by root at startup).
		if i := slices.IndexFunc(kept, func(k Link) bool { return k.Name == l.Name && k.Target == l.Target && stands(k) }); i >= 0 {
			made = append(made, kept[i])
			continue
		}
		ok, why := h.link(l, kept)
		if ok {
			made = append(made, l)
			continue
		}
		problems = append(problems, why)
	}
	for _, l := range kept {
		if slices.ContainsFunc(made, func(m Link) bool { return m.Path() == l.Path() }) {
			continue
		}
		if err := h.unlink(l, kept); err != nil {
			problems = append(problems, "Failed to remove "+l.Name+" link in "+l.Folder+": "+err.Error())
			made = append(made, l)
		}
	}
	if !slices.Equal(made, kept) {
		if err := h.keepLinks(made); err != nil {
			problems = append(problems, "Failed to save links record: "+err.Error())
		}
	}
	h.setTrouble(problems)
	return h.Trouble()
}

// Reports whether link l currently exists on disk and points to l.Target.
func stands(l Link) bool {
	if runtime.GOOS == "windows" {
		data, err := os.ReadFile(l.Path())
		return err == nil && string(data) == shim(l.Target)
	}
	to, err := os.Readlink(l.Path())
	return err == nil && to == l.Target
}

// Unlinked returns diagnostic messages for expected program links that are missing or blocked without modifying disk.
func (h *Packages) Unlinked() []string {
	if !h.Linking() {
		return nil
	}
	folder := LinkFolder()
	wanted, problems := h.linkable(folder)
	kept := h.Links()
	for _, l := range wanted {
		if slices.ContainsFunc(kept, func(k Link) bool { return k.Name == l.Name && k.Target == l.Target && stands(k) }) {
			continue
		}
		if fsx.Lexists(l.Path()) && !h.ours(l.Path(), kept) {
			problems = append(problems, l.Path()+" already exists (not managed by icebath), skipping "+l.Name+" link.")
			continue
		}
		problems = append(problems, l.Name+" is not linked in "+folder+".")
	}
	for i, problem := range problems {
		problems[i] = strs.Full(problem)
	}
	return problems
}

// Maximum wait time when acquiring the links lock during Unlink.
const linkWait = 10 * time.Second

// Unlink removes all program links managed by icebath.
func (h *Packages) Unlink(ctx context.Context) error {
	release, err := fsx.Lock(ctx, h.linksPath()+".lock", linkWait)
	if err != nil {
		return err
	}
	defer release()
	kept := h.Links()
	var errs []error
	var stays []Link
	for _, l := range kept {
		if err := h.unlink(l, kept); err != nil {
			errs = append(errs, err)
			stays = append(stays, l)
		}
	}
	if err := h.keepLinks(stays); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Trouble returns diagnostic errors recorded by the last Upkeep run.
func (h *Packages) Trouble() []string {
	h.linked.mu.Lock()
	defer h.linked.mu.Unlock()
	return slices.Clone(h.linked.trouble)
}

// setTrouble normalizes and stores link diagnostic messages.
func (h *Packages) setTrouble(problems []string) {
	said := make([]string, len(problems))
	for i, problem := range problems {
		said[i] = strs.Full(problem)
	}
	h.linked.mu.Lock()
	defer h.linked.mu.Unlock()
	h.linked.trouble = said
}
