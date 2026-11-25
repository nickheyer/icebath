package fsx

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Why a process that is not elevated could not repair what the administrators of Windows hold
var ErrNotElevated = errors.New("This needs icebath run as administrator, as the administrators hold what is to be given back.")

// What the repair of a folder an elevated process left to the administrators sees of one entry of the folder's tree
type Seen struct {
	Path string
	// It is a folder; it is a link, a junction or another reparse point, which the repair never grants through
	Dir, Reparse bool
	// Names a file has, more than one for a file linked under other names that may be outside the tree
	Names int
	// Where the system says the entry is once every link on its way is followed, empty when not told; one placed elsewhere than its own
	// place below the root is no part of the tree
	Final string
	// The user of this process may already do anything with it, and for a folder so may with what comes to be in it
	Granted bool
	// Why it could not be looked at, empty when it could; such an entry is granted, its look made again as the grant opens it
	Problem string
}

// One grant of the repair: the user of this process given full control of the entry, inherited by what is in it for a folder. Bounded
// says a link lies somewhere below the folder, so the grant must not be carried down the tree by the system, as icacls carries it
type Grant struct {
	Path    string
	Dir     bool
	Bounded bool
}

// An entry the repair leaves as it is, and why
type Skip struct {
	Path, Why string
}

// What a repair of a tree would change, or changed: the grants, the entries left and why, how many already were the user's, and once
// made, how many grants took and those that failed
type Repair struct {
	Grants  []Grant
	Skips   []Skip
	Kept    int
	Granted int
	Failed  []Skip
}

// Whether two paths are one as Windows compares them: case folded, separators and a trailing separator not counted
func samePath(a, b string) bool {
	clean := func(path string) string {
		return strings.TrimRight(strings.ReplaceAll(filepath.Clean(path), `\`, "/"), "/")
	}
	return strings.EqualFold(clean(a), clean(b))
}

// Whether the path lies below the folder, as Windows compares paths
func beneath(path, folder string) bool {
	clean := func(p string) string { return strings.TrimRight(strings.ReplaceAll(filepath.Clean(p), `\`, "/"), "/") }
	p, f := strings.ToLower(clean(path)), strings.ToLower(clean(folder))
	return strings.HasPrefix(p, f+"/")
}

// Plans the repair of the tree at the root, whose own place the system names real, from what was seen of its entries: each entry the user
// lacks full control of is granted it, a folder's grant inherited by what comes to be in it; nothing is granted to or through a link, a
// junction or another reparse point, to anything below one, to a file with other names, or to an entry the system places elsewhere than
// the tree. A folder holding any of those below it is granted on its own alone. Folders come before what is in them
func Plan(root, real string, seen []Seen) Repair {
	entries := slices.Clone(seen)
	depth := func(path string) int { return strings.Count(strings.ReplaceAll(filepath.Clean(path), `\`, "/"), "/") }
	slices.SortStableFunc(entries, func(a, b Seen) int {
		if d := depth(a.Path) - depth(b.Path); d != 0 {
			return d
		}
		return strings.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path))
	})
	var out Repair
	var links []string
	left := map[string]bool{}
	skip := func(path, why string) {
		out.Skips = append(out.Skips, Skip{Path: path, Why: why})
		left[path] = true
	}
	for _, e := range entries {
		if e.Reparse {
			links = append(links, e.Path)
		}
	}
	for _, e := range entries {
		if i := slices.IndexFunc(links, func(link string) bool { return beneath(e.Path, link) }); i >= 0 {
			skip(e.Path, "it is below "+links[i]+", a link the repair never passes")
			continue
		}
		rel, err := filepath.Rel(root, e.Path)
		switch {
		case err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)):
			skip(e.Path, "it is not in "+root)
			continue
		case e.Reparse:
			skip(e.Path, "it is a link, a junction or another reparse point, which the repair never grants through")
			continue
		case !e.Dir && e.Names > 1:
			skip(e.Path, "it is a file of "+strconv.Itoa(e.Names)+" names, whose others may be outside "+root)
			continue
		case e.Final != "" && real != "" && !samePath(e.Final, filepath.Join(real, rel)):
			skip(e.Path, "the system places it at "+e.Final+", outside "+root)
			continue
		case e.Granted && e.Problem == "":
			out.Kept++
			continue
		}
		out.Grants = append(out.Grants, Grant{Path: e.Path, Dir: e.Dir})
	}
	for i, g := range out.Grants {
		if !g.Dir {
			continue
		}
		for path := range left {
			if beneath(path, g.Path) {
				out.Grants[i].Bounded = true
				break
			}
		}
	}
	return out
}

// What a person runs to have a folder this process may not use back: on Windows the inherited access list put back from an administrator's
// prompt, elsewhere the folder given to them
func Remedy(path string) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`From a terminal run as administrator: icacls "%s" /reset /t`, path)
	}
	return fmt.Sprintf(`Run: sudo chown -R "$(id -un)" "%s"`, path)
}
