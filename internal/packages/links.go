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

	"github.com/nickheyer/icebath/v2/internal/install"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A command of a program icebath installed, linked into a folder of commands on PATH so every program finds it
type Link struct {
	// Name of the command, the program it is of and the program file it runs
	Name    string `json:"name"`
	Package string `json:"package"`
	Target  string `json:"target"`
	// Folder it is linked into
	Folder string `json:"folder"`
}

// File of the link: a link to the program, or on Windows a command file that runs it
func (l Link) Path() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(l.Folder, l.Name+".cmd")
	}
	return filepath.Join(l.Folder, l.Name)
}

// What a command file icebath writes on Windows to run a program starts with, which tells it from one a user wrote
const shimMark = "@rem icebath"

// Command file of Windows that runs the program with the arguments it is given
func shim(target string) string {
	return shimMark + "\r\n@\"" + target + "\" %*\r\n"
}

// What the links stand at after the last look at them: the problems found, guarded by the lock
type linking struct {
	mu      sync.Mutex
	trouble []string
}

// Whether the commands of the programs are to be linked onto PATH: always in the image, elsewhere while the settings ask for it
func (h *Packages) Linking() bool {
	return InImage() || h.config.GetBool(packagesconfig.LinkPrograms)
}

// Folder the commands are linked into: the folder of commands every account's PATH holds, in the image when this process may write it, as
// it starts as root, and for an install for everyone of the computer. Otherwise the folder of commands of the user's own, where the icebath
// command is put on PATH
func LinkFolder() string {
	if runtime.GOOS != "windows" && (InImage() || installation().System()) {
		if system := install.Bin(true); writable(system) {
			return system
		}
	}
	return install.Bin(false)
}

// Whether this process may make files in the folder
func writable(dir string) bool {
	probe, err := os.CreateTemp(dir, ".icebath-probe-")
	if err != nil {
		return false
	}
	probe.Close()
	os.Remove(probe.Name())
	return true
}

// File of the links made
func (h *Packages) linksPath() string {
	return filepath.Join(h.stateDir(), "links.json")
}

// The links made, as last kept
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

// Keeps the links made
func (h *Packages) keepLinks(links []Link) error {
	data, err := json.MarshalIndent(links, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(h.linksPath(), data, 0o600)
}

// The commands of every installed program that has some to link, each with the program file it runs, in the folder given. And why the
// commands of a program can't be linked, as sentences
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
			problems = append(problems, fmt.Sprintf("%s is installed, but none of %s is among its programs.", name, strs.Or(p.Linked)))
		}
	}
	return links, problems
}

// Whether the file at the path is one icebath made for a link: a link to a program of the store or one it kept, or on Windows a command
// file it wrote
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

// Makes the link, or puts it right, unless a file icebath did not make is in its place: whether it stands as it should now, and why not
func (h *Packages) link(l Link, kept []Link) (bool, string) {
	path := l.Path()
	if runtime.GOOS == "windows" {
		if data, err := os.ReadFile(path); err == nil {
			if string(data) == shim(l.Target) {
				return true, ""
			}
			if !h.ours(path, kept) {
				return false, path + " is a file icebath did not make, so " + l.Name + " is not linked there."
			}
		}
		if err := fsx.Write(path, []byte(shim(l.Target)), 0o755); err != nil {
			return false, l.Name + " could not be linked into " + l.Folder + ": " + err.Error()
		}
		return true, ""
	}
	if to, err := os.Readlink(path); err == nil && to == l.Target {
		return true, ""
	}
	if fsx.Lexists(path) && !h.ours(path, kept) {
		return false, path + " is a file icebath did not make, so " + l.Name + " is not linked there."
	}
	if err := os.MkdirAll(l.Folder, 0o755); err != nil {
		return false, l.Name + " could not be linked into " + l.Folder + ": " + err.Error()
	}
	// The link is made beside it and moved over it, so the command is never missing on the way
	staged := path + ".icebath-" + strs.Random(6)
	if err := os.Symlink(l.Target, staged); err != nil {
		return false, l.Name + " could not be linked into " + l.Folder + ": " + err.Error()
	}
	if err := os.Rename(staged, path); err != nil {
		os.Remove(staged)
		return false, l.Name + " could not be linked into " + l.Folder + ": " + err.Error()
	}
	return true, ""
}

// Removes the link, unless the file in its place is no longer one icebath made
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

// One look at what the package manager keeps right while icebath runs: in the image, the programs whose archives it carries installed
// with no network when they are not. The commands of the programs linked onto PATH while they are to be, a link put right whose program
// moved, and those it made removed once their program went, their folder changed or the links are no longer wanted. The problems it found,
// which are kept for Trouble
func (h *Packages) Upkeep(ctx context.Context) []string {
	var problems []string
	if InImage() {
		problems = append(problems, h.installCarried(ctx)...)
	}
	release, free, err := fsx.TryLock(h.linksPath() + ".lock")
	if err != nil || !free {
		// Another icebath of this computer looks at the links now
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
		// A link made before that stands, in whichever folder it was made, such as the one every account reaches made as the image first
		// started as root, is kept where it is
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
			problems = append(problems, "The link of "+l.Name+" in "+l.Folder+" could not be removed: "+err.Error())
			made = append(made, l)
		}
	}
	if !slices.Equal(made, kept) {
		if err := h.keepLinks(made); err != nil {
			problems = append(problems, "The links made could not be kept: "+err.Error())
		}
	}
	h.setTrouble(problems)
	return h.Trouble()
}

// Whether the link stands as it was made: the link points at its program, or on Windows the command file runs it
func stands(l Link) bool {
	if runtime.GOOS == "windows" {
		data, err := os.ReadFile(l.Path())
		return err == nil && string(data) == shim(l.Target)
	}
	to, err := os.Readlink(l.Path())
	return err == nil && to == l.Target
}

// What keeps the commands of the programs from standing on PATH as they should, read without changing anything, each a whole sentence: a
// program whose commands can't be found, a command not linked, a file icebath did not make in its place. None while they are not to be linked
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
			problems = append(problems, l.Path()+" is a file icebath did not make, so "+l.Name+" is not linked there.")
			continue
		}
		problems = append(problems, l.Name+" is not linked into "+folder+".")
	}
	for i, problem := range problems {
		problems[i] = strs.Full(problem)
	}
	return problems
}

// Longest a removal of the links waits for another icebath that looks at them
const linkWait = 10 * time.Second

// Removes every link icebath made of the commands of the programs, as an uninstall does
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

// What the last look at the links found wrong, none when everything stands
func (h *Packages) Trouble() []string {
	h.linked.mu.Lock()
	defer h.linked.mu.Unlock()
	return slices.Clone(h.linked.trouble)
}

// Keeps what the look found wrong, each a whole sentence
func (h *Packages) setTrouble(problems []string) {
	said := make([]string, len(problems))
	for i, problem := range problems {
		said[i] = strs.Full(problem)
	}
	h.linked.mu.Lock()
	defer h.linked.mu.Unlock()
	h.linked.trouble = said
}
