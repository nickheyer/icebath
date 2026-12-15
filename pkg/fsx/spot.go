package fsx

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// mostHops is how many links in a row a create follows before the kernel gives up with ELOOP.
const mostHops = 40

// Spot is a path placed once for many comparisons: every form that reaches it, case folded, and the existing entries at and above it.
type Spot struct {
	forms []string
	above []ancestor
}

// Place reads path once for comparisons with In: as written and made absolute, with links resolved, and as the file a create through a
// final link lands on (Target), each case folded, plus the existing entries at and above the resolved and target forms read without
// following a link. An empty path places nowhere and is in nothing.
func Place(path string) Spot {
	if path == "" {
		return Spot{}
	}
	var p Spot
	resolved, target := Resolved(path), Target(path)
	for _, form := range []string{absolute(path), resolved, target} {
		if folded := FoldAll(form); !slices.Contains(p.forms, folded) {
			p.forms = append(p.forms, folded)
		}
	}
	p.above = ancestors(resolved)
	if target != resolved {
		p.above = append(p.above, ancestors(target)...)
	}
	return p
}

// In reports whether p names root or lies inside it, comparing every form of p with every form of root, and the existing entries above p
// with those above root by identity where the names below them nest. It answers what Covers answers for the two paths.
func (p Spot) In(root Spot) bool {
	for _, form := range p.forms {
		for _, base := range root.forms {
			if Within(form, base) {
				return true
			}
		}
	}
	for _, at := range p.above {
		for _, base := range root.above {
			if os.SameFile(at.info, base.info) && Within(at.rest, base.rest) {
				return true
			}
		}
	}
	return false
}

// Target returns the path that creating or opening path would reach: it resolves links in parent
// directories and expands trailing symlinks (including dangling ones) up to mostHops iterations,
// matching kernel resolution. Paths ending in "." or ".." resolve via Resolved.
func Target(path string) string {
	sep := string(filepath.Separator)
	cur := path
	if !filepath.IsAbs(cur) {
		if wd, err := os.Getwd(); err == nil {
			cur = wd + sep + cur
		}
	}
	for range mostHops {
		// Split by hand: filepath.Dir would clean "a/link/.." lexically, where the kernel climbs from the link's target.
		volume := filepath.VolumeName(cur)
		trimmed := strings.TrimRight(cur[len(volume):], "/"+sep)
		at := strings.LastIndexAny(trimmed, "/"+sep)
		base := trimmed[at+1:]
		if at < 0 || base == "." || base == ".." {
			return Resolved(cur)
		}
		parent := volume + trimmed[:at]
		if trimmed[:at] == "" {
			parent = volume + sep
		}
		parent = Resolved(parent)
		cur = filepath.Join(parent, base)
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&fs.ModeSymlink == 0 {
			return cur
		}
		link, err := os.Readlink(cur)
		if err != nil {
			return cur
		}
		if !filepath.IsAbs(link) {
			link = parent + sep + link
		}
		cur = link
	}
	return cur
}
