package packages

import (
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// archiveLink tracks a single symlink or hard link entry during archive extraction.
type archiveLink struct {
	// member is the original archive entry name for diagnostics, and at is the normalized target path.
	member, at string
	// name is the link target (relative to the link directory for symlinks, or archive-relative for hard links).
	name string
	hard bool
	// lexical is the unnormalized destination path under root, and target is the created symlink path.
	lexical, target string
	// plain is set after symlink creation fails so subsequent rounds use copy/hardlink fallbacks.
	plain bool
	// state tracks the latest placement pass result.
	state linkState
}

// linkState represents the result of one placeLinks pass for a link.
type linkState int

const (
	// linkPlaced: satisfied via hard link, file copy, directory copy, or intentionally skipped.
	linkPlaced linkState = iota
	// linkMade: created as a real symbolic link.
	linkMade
	// linkMissing: target does not exist yet.
	linkMissing
	// linkBehind: blocked by another unplaced link along the source or destination path.
	linkBehind
	// linkHolding: target directory still contains unplaced links needed before mirroring it.
	linkHolding
)

// Disk budget charges for metadata-only entries (directories and hard links).
const (
	folderCost = 4096
	nameCost   = 256
)

// linkRounds caps dependency-resolution passes in placeLinks. Each round unblocks links with
// targets placed in the preceding round, so a symlink chain takes one pass per hop. Real
// operating systems reject chains deeper than a few dozen hops, and capping rounds prevents
// pathological archives from causing quadratic work.
const linkRounds = 64

// placeLinks creates extracted symlinks and hard links under root after regular files and
// directories are written. Real symlinks are preferred when supported. Where symlink creation is
// unavailable (for example, unprivileged Windows or volumes without symlink support), fallbackLink
// materializes the target via hard links or directory mirrors so unpacked binaries still find
// their libraries and assets.
//
// Links are placed in dependency order rather than archive order (for example, libfoo.so.1 ->
// libfoo.so.1.2.3 before libfoo.so -> libfoo.so.1) because fallbacks and Windows directory symlinks
// need the resolved target to exist first. Any links still unresolved after progress stalls are
// either written as dangling symlinks where supported or skipped with a warning.
//
// Every link is checked against root using OS-style component-by-component resolution (linkSource)
// before placement and re-verified once all symlinks exist.
func placeLinks(root string, links []archiveLink, budget *extractBudget) error {
	var pending []*archiveLink
	for i := range links {
		l := &links[i]
		clean, err := relative(l.at)
		if err != nil {
			return err
		}
		if l.at == "" || clean == "." {
			continue
		}
		if fsx.Rooted(l.name) {
			return &UnsafeMember{Member: l.member, Reason: "is a link to an absolute path"}
		}
		l.lexical = filepath.Join(root, filepath.FromSlash(clean))
		pending = append(pending, l)
	}
	var made []*archiveLink
	for round := 1; len(pending) > 0; round++ {
		view := viewOf(root, pending)
		var rest []*archiveLink
		moved := false
		for _, l := range pending {
			source, err := l.source(root)
			if err != nil {
				return err
			}
			switch _, err := os.Stat(source); {
			case view.waits(l, source):
				l.state = linkBehind
			case err != nil:
				l.state = linkMissing
			default:
				if l.state, err = l.put(root, source, view, budget); err != nil {
					return err
				}
			}
			switch l.state {
			case linkPlaced:
				moved = true
				view.placed(l)
			case linkMade:
				made, moved = append(made, l), true
				view.placed(l)
			default:
				rest = append(rest, l)
			}
		}
		if !moved || round >= linkRounds {
			// No more links can make progress (or depth limit reached). Flush stalled links by
			// lowest state first: dangling targets, then cycles or deep chains, then cyclic
			// directory mirrors.
			state := linkHolding
			for _, l := range rest {
				state = min(state, l.state)
			}
			var kept []*archiveLink
			for _, l := range rest {
				switch {
				case l.state != state:
					kept = append(kept, l)
				case state == linkHolding:
					l.left("target directory contains cyclic links")
				default:
					written, err := l.written(root)
					if err != nil {
						return err
					}
					switch {
					case written:
						made = append(made, l)
					case state == linkMissing:
						l.left("target does not exist in the archive")
					default:
						l.left("link forms a cycle or exceeds the symlink depth limit")
					}
				}
			}
			rest = kept
		}
		pending = rest
	}
	for _, l := range made {
		// Read back the symlink target in case a later archive entry overwrote the same path.
		text, err := os.Readlink(l.target)
		if err != nil {
			continue
		}
		if !fsx.Within(linkSource(l.target, text), root) {
			os.Remove(l.target)
			return &UnsafeMember{Member: l.member, Reason: "would link outside the destination"}
		}
	}
	return nil
}

// source resolves l's current target path and rejects any link escaping root.
func (l *archiveLink) source(root string) (string, error) {
	var source string
	if l.hard {
		clean, err := relative(l.name)
		if err != nil {
			return "", &UnsafeMember{Member: l.member, Reason: "would link outside the destination"}
		}
		source = fsx.Resolved(filepath.Join(root, filepath.FromSlash(clean)))
	} else {
		source = linkSource(l.lexical, l.name)
	}
	if !fsx.Within(source, root) {
		return "", &UnsafeMember{Member: l.member, Reason: "would link outside the destination"}
	}
	return source, nil
}

// makeSymlink creates symbolic links during archive extraction (overridden in tests to exercise fallbacks).
var makeSymlink = os.Symlink

// put writes l using a real symlink when allowed, or delegates to fallbackLink otherwise.
func (l *archiveLink) put(root, source string, view *linkView, budget *extractBudget) (linkState, error) {
	target, err := place(root, l.at)
	if err != nil {
		return linkPlaced, err
	}
	if target == "" {
		return linkPlaced, nil
	}
	os.Remove(target)
	if !l.hard && !l.plain {
		if makeSymlink(filepath.FromSlash(l.name), target) == nil {
			l.target = target
			return linkMade, nil
		}
		l.plain = true
	}
	return fallbackLink(root, l, source, target, view, budget)
}

// written creates l as a dangling symlink when supported. Hard links require an existing target
// file, so they always return false here.
func (l *archiveLink) written(root string) (bool, error) {
	if l.hard || l.plain {
		return false, nil
	}
	target, err := place(root, l.at)
	if err != nil || target == "" {
		return false, err
	}
	os.Remove(target)
	if makeSymlink(filepath.FromSlash(l.name), target) != nil {
		l.plain = true
		return false, nil
	}
	l.target = target
	return true, nil
}

// left logs a warning when an archive link is skipped on a system without symlink support.
func (l *archiveLink) left(why string) {
	log.Warn().Str("member", l.member).Str("leads_to", l.name).
		Msg("Skipped archive link (" + why + ") because this system cannot create symlinks")
}

// fallbackLink materializes a link targeting source inside root when symlinks cannot be
// created: regular files are hard-linked or copied via sameFile, and directories are mirrored via
// mirrorFolder. Hard links only target regular files.
//
// Directories are mirrored rather than using Windows junctions because junctions embed absolute
// paths that would break when the staging tree is renamed to its final install location. Self-
// referencing ancestor links are skipped, and directories with pending inner links defer until
// those links settle (linkHolding).
func fallbackLink(root string, l *archiveLink, source, target string, view *linkView, budget *extractBudget) (linkState, error) {
	if !fsx.Within(fsx.Resolved(source), root) {
		return linkPlaced, &UnsafeMember{Member: l.member, Reason: "would link outside the destination"}
	}
	info, err := os.Stat(source)
	if err != nil {
		return linkPlaced, err
	}
	switch {
	case info.Mode().IsRegular():
		return linkPlaced, sameFile(l.member, source, target, budget)
	case l.hard:
		return linkPlaced, &UnsafeMember{Member: l.member, Reason: "is a hard link to something that is not a file"}
	case !info.IsDir():
		return linkPlaced, &UnsafeMember{Member: l.member, Reason: "cannot create link and target is not a copyable file"}
	}
	top := view.keys[l]
	if fsx.Within(top, source) {
		l.left("target is an ancestor directory containing the link")
		return linkPlaced, nil
	}
	if view.inside[fsx.Fold(source)] > 0 {
		return linkHolding, nil
	}
	return linkPlaced, mirrorFolder(root, l.member, source, target, top, budget, map[string]bool{fsx.Fold(source): true})
}

// sameFile creates a hard link from target to source, falling back to copying the file (charged
// against budget) if the filesystem does not support hard links.
func sameFile(member, source, target string, budget *extractBudget) error {
	if os.Link(source, target) == nil {
		return budget.take(member, nameCost)
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if err := budget.take(member, info.Size()); err != nil {
		return err
	}
	return fsx.Copy(source, target)
}

// mirrorFolder recursively mirrors directory source into target, preserving existing entries at
// target and hard-linking or copying regular files via sameFile. Symlinks inside source are
// followed if they stay within root. top and above prevent infinite recursion on cyclic links.
func mirrorFolder(root, member, source, target, top string, budget *extractBudget, above map[string]bool) error {
	if err := os.MkdirAll(target, 0o777); err != nil {
		return err
	}
	if err := budget.take(member, folderCost); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		to := filepath.Join(target, entry.Name())
		there, err := os.Lstat(to)
		if err == nil && !there.IsDir() {
			continue
		}
		from, err := fsx.Real(filepath.Join(source, entry.Name()))
		if err != nil || !fsx.Within(from, root) {
			continue
		}
		info, err := os.Stat(from)
		switch {
		case err != nil:
		case info.Mode().IsRegular():
			if there != nil {
				continue
			}
			if err := sameFile(member, from, to, budget); err != nil {
				return err
			}
		case info.IsDir():
			key := fsx.Fold(from)
			if above[key] || fsx.Within(top, from) {
				continue
			}
			above[key] = true
			err := mirrorFolder(root, member, from, to, top, budget, above)
			delete(above, key)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// linkView indexes pending link destinations for one pass of placeLinks.
type linkView struct {
	root string
	// keys maps each pending link to its resolved parent directory joined with its base name.
	keys map[*archiveLink]string
	// at counts pending links per folded path, and inside counts pending links under each folded directory.
	at, inside map[string]int
}

func viewOf(root string, pending []*archiveLink) *linkView {
	v := &linkView{root: root, keys: map[*archiveLink]string{}, at: map[string]int{}, inside: map[string]int{}}
	for _, l := range pending {
		key := filepath.Join(fsx.Resolved(filepath.Dir(l.lexical)), filepath.Base(l.lexical))
		v.keys[l] = key
		v.at[fsx.Fold(key)]++
		for dir := filepath.Dir(key); fsx.Within(dir, root); dir = filepath.Dir(dir) {
			v.inside[fsx.Fold(dir)]++
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return v
}

// placed removes l from the pending index so later links in the same pass stop waiting for it.
func (v *linkView) placed(l *archiveLink) {
	key := v.keys[l]
	v.at[fsx.Fold(key)]--
	for dir := filepath.Dir(key); fsx.Within(dir, v.root); dir = filepath.Dir(dir) {
		v.inside[fsx.Fold(dir)]--
		if filepath.Dir(dir) == dir {
			break
		}
	}
}

// waits reports whether l must defer because another pending link lies along source or along an
// ancestor of l's own destination path.
func (v *linkView) waits(l *archiveLink, source string) bool {
	return v.passes(source) || v.passes(filepath.Dir(v.keys[l]))
}

// passes reports whether any pending link sits at path or an ancestor directory inside root.
func (v *linkView) passes(path string) bool {
	for fsx.Below(path, v.root) {
		if v.at[fsx.Fold(path)] > 0 {
			return true
		}
		path = filepath.Dir(path)
	}
	return false
}

// linkSource resolves linkname relative to target's real parent directory one component at a time,
// matching kernel symlink resolution (where intermediate symlinks expand before processing "..").
// Plain lexical cleaning gets two escape cases wrong: ".." climbing out through an ancestor
// symlink (s -> . then s/t -> ../x escapes root) and ".." following an intermediate symlink
// (m -> . then x -> m/../y escapes root). Missing components stay lexical until the final pass
// re-checks every created symlink.
func linkSource(target, linkname string) string {
	at := fsx.Resolved(filepath.Dir(target))
	part := ""
	for rest := linkname; rest != ""; {
		cut := len(rest)
		for i := 0; i < len(rest); i++ {
			if rest[i] == '/' || rest[i] == filepath.Separator {
				cut = i
				break
			}
		}
		part, rest = rest[:cut], rest[min(cut+1, len(rest)):]
		switch part {
		case "", ".":
		case "..":
			at = filepath.Dir(at)
		default:
			at = fsx.Resolved(filepath.Join(at, part))
		}
	}
	return at
}
