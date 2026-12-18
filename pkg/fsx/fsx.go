// Package fsx provides shared filesystem utilities: atomic writes, advisory locks, path resolution, and directory operations.
package fsx

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Write atomically writes data to path via a sibling temporary file, fsynced and renamed into place with perm.
// Missing parent directories are created with traverse bits derived from perm.
func Write(path string, data []byte, perm os.FileMode) error {
	return write(path, data, perm, perm, true)
}

// Publish atomically replaces path with data like Write but returns without waiting for the disk. Readers on this computer see the old
// content or the new content and never a partial file. A system crash before the system writes the file out on its own schedule can
// leave the old content, the new content or an empty file, so Publish suits files that only running processes read. A Draft with the
// same content makes a published file durable later, away from the writer.
func Publish(path string, data []byte, perm os.FileMode) error {
	return write(path, data, perm, perm, false)
}

// Draft is content for a file, written to a temporary file beside it and flushed to the disk, waiting for Commit to put it in place.
// It splits Write in two for a caller that publishes the file without waiting for the disk and makes it durable later: the slow flush
// runs outside the caller's lock, and Commit runs under it once the caller has checked that the file should still get this content.
// The file itself is never held open, which on Windows would refuse the caller's next Publish over it.
type Draft struct {
	temp, path string
}

// NewDraft writes data for path to a temporary file beside it with perm, flushed to the disk, creating missing parent directories with
// traverse bits derived from perm.
func NewDraft(path string, data []byte, perm os.FileMode) (*Draft, error) {
	temp, err := stage(path, data, perm, perm, true)
	if err != nil {
		return nil, err
	}
	return &Draft{temp: temp, path: path}, nil
}

// Commit renames the draft over its file in a single attempt, so a caller holding its own lock never waits out another process that has
// the file open. On failure the draft stays for another Commit or for Drop.
func (d *Draft) Commit() error {
	return os.Rename(d.temp, d.path)
}

// Sync makes a committed draft's rename durable.
func (d *Draft) Sync() {
	syncDir(filepath.Dir(d.path))
}

// Drop removes an uncommitted draft.
func (d *Draft) Drop() {
	os.Remove(d.temp)
}

// Replace atomically writes data to path, preserving an existing file's permissions and setgid bit (using perm for new files).
func Replace(path string, data []byte, perm os.FileMode) error {
	return Keep(path, data, perm, true)
}

// Keep atomically writes data to path, preserving an existing file's permissions and setgid bit (or perm for new files).
// When others is false, world permission bits are cleared. On Windows, only read-only status is preserved.
func Keep(path string, data []byte, perm os.FileMode, others bool) error {
	mode := perm
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode() & (fs.ModePerm | fs.ModeSetgid)
		if !others {
			mode &^= 0o007
		}
	}
	return write(path, data, mode, perm, true)
}

// write replaces path with data through a sibling temporary file renamed into place with perm, creating missing folders from folder.
// When durable is true the data reaches the disk before the rename and the rename reaches it before write returns.
func write(path string, data []byte, perm, folder os.FileMode, durable bool) error {
	temp, err := stage(path, data, perm, folder, durable)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	if err := Retry(func() error { return os.Rename(temp, path) }); err != nil {
		return err
	}
	if durable {
		syncDir(filepath.Dir(path))
	}
	return nil
}

// stage writes data to a new temporary file beside path with perm and returns its name for the caller to rename or remove, creating
// missing folders from folder. When durable is true the data reaches the disk before stage returns. No temporary file is left on error.
func stage(path string, data []byte, perm, folder os.FileMode, durable bool) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, folder.Perm()|folder.Perm()&0o444>>2); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", err
	}
	// Restrict access before writing any bytes so unauthorized accounts cannot read or write the
	// file. On Windows, the replaced file's mode does not reflect its ACL, so the caller's mode governs.
	err = Restrict(f, folder)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil && durable {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = chmod(f.Name(), perm)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// chmod sets perm on the file at name. A refusal on Windows is ignored, since the mode there only sets the read-only attribute and
// Restrict already set the access. A refused setgid bit is dropped: BSD systems reject setgid on files owned by a group the writer does
// not belong to, and Linux silently clears it.
func chmod(name string, perm os.FileMode) error {
	err := os.Chmod(name, perm)
	if err == nil || runtime.GOOS == "windows" || perm&fs.ModeSetgid != 0 && os.Chmod(name, perm&^fs.ModeSetgid) == nil {
		return nil
	}
	return err
}

// Retry retries operation with exponential backoff (~3s total) when Held reports transient file locks (such as Windows antivirus).
func Retry(operation func() error) error {
	delay := 100 * time.Millisecond
	for i := 0; ; i++ {
		err := operation()
		if err == nil || i >= 5 || !Held(err) {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
}

// Copy copies src contents, permission bits, and modification time to dst.
func Copy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, st.Mode().Perm()|0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(dst, st.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(dst, time.Now(), st.ModTime())
}

// Exists reports whether path exists after following symlinks.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Lexists reports whether path exists without following a final symlink.
func Lexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// mostLinks is the maximum symlink hop count allowed during path resolution, matching Go's resolver.
const mostLinks = 255

// Loops reports whether resolving path encounters a symlink cycle or exceeds mostLinks hops.
// It walks path components with os.Readlink to handle ".." after symlinks portably (on Windows, ".." is lexical).
func Loops(path string) bool {
	switch {
	case runtime.GOOS == "windows":
		abs, err := filepath.Abs(path)
		if err != nil {
			return false
		}
		path = abs
	case !filepath.IsAbs(path):
		// Prepend the working directory uncleaned so ".." segments are resolved along with symlinks.
		wd, err := os.Getwd()
		if err != nil {
			return false
		}
		path = wd + string(filepath.Separator) + path
	}
	separators := "/" + string(filepath.Separator)
	volume := filepath.VolumeName(path)
	// done is the resolved prefix walked so far; rest is the remaining path segments.
	done, rest := volume+string(filepath.Separator), path[len(volume):]
	for links := 0; ; {
		if rest = strings.TrimLeft(rest, separators); rest == "" {
			return false
		}
		name := rest
		if at := strings.IndexAny(rest, separators); at >= 0 {
			name, rest = rest[:at], rest[at:]
		} else {
			rest = ""
		}
		switch name {
		case ".":
			continue
		case "..":
			done = filepath.Dir(done)
			continue
		}
		next := filepath.Join(done, name)
		info, err := os.Lstat(next)
		if err != nil {
			return false
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
			done = next
			continue
		}
		// Symlink or Windows junction (reported as ModeIrregular, readable via os.Readlink).
		target, err := os.Readlink(next)
		switch {
		case err != nil && info.Mode()&fs.ModeSymlink == 0:
			done = next
			continue
		case err != nil:
			return false
		}
		if links++; links > mostLinks {
			return true
		}
		if filepath.VolumeName(target) != "" && !filepath.IsAbs(target) {
			// Drive-relative target (Windows-only, e.g. "C:foo").
			if target, err = filepath.Abs(target); err != nil {
				return false
			}
		}
		switch {
		case filepath.IsAbs(target):
			root := filepath.VolumeName(target)
			done, target = root+string(filepath.Separator), target[len(root):]
		case target != "" && os.IsPathSeparator(target[0]):
			// Volume-root-relative target (Windows-only, e.g. "\foo").
			done = filepath.VolumeName(done) + string(filepath.Separator)
		}
		rest = target + string(filepath.Separator) + rest
	}
}

// IsDir reports whether path resolves to a directory.
func IsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// IsFile reports whether path resolves to a regular file.
func IsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// ExpandHome expands a leading "~" to the current user's home directory, returning path unchanged if unavailable.
func ExpandHome(path string) string {
	home, _ := os.UserHomeDir()
	return Expand(path, home)
}

// Expand expands a leading "~" to home, returning path unchanged when home is empty.
func Expand(path, home string) string {
	if home == "" || path != "~" && !strings.HasPrefix(path, "~/") && !(runtime.GOOS == "windows" && strings.HasPrefix(path, `~\`)) {
		return path
	}
	return home + path[1:]
}

// ExpandFrom expands a leading "~" using HOME from getenv, falling back to os.UserHomeDir.
func ExpandFrom(path string, getenv func(name string) string) string {
	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		return Expand(path, home)
	}
	return ExpandHome(path)
}

// Tilde cleans path and replaces a leading home directory prefix with "~".
func Tilde(path string) string {
	path = filepath.Clean(path)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	rel, err := filepath.Rel(home, path)
	switch {
	case err != nil || !filepath.IsLocal(rel):
		return path
	case rel == ".":
		return "~"
	}
	return "~/" + filepath.ToSlash(rel)
}

// Within reports whether path equals root or lies beneath it after cleaning.
func Within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// Rooted reports whether target (such as an untrusted archive link target) is anchored rather than
// relative: an absolute path, a path with a volume name, or a path starting with "/" or "\".
// On Windows, a leading separator resolves against the current drive root even though filepath.IsAbs
// treats it as relative. Both separators are checked on all platforms because archives travel across OSes.
func Rooted(target string) bool {
	return filepath.IsAbs(target) || filepath.VolumeName(target) != "" || strings.HasPrefix(target, "/") || strings.HasPrefix(target, `\`)
}

// Below reports whether path lies strictly beneath root after cleaning.
func Below(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// Resolved converts path to an absolute path and follows the links on the existing part of it, symbolic links and Windows junctions
// alike (Real), leaving non-existent trailing segments intact.
func Resolved(path string) string {
	if !filepath.IsAbs(path) {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	return followed(path)
}

// Written expands a leading "~" and resolves symlinks via Resolved.
func Written(path string) string {
	return Resolved(ExpandHome(path))
}

// followed resolves the links along the existing prefix of path (Real) by peeling trailing segments until the rest resolves.
func followed(path string) string {
	return followedFrom(path, 0)
}

// followedFrom resolves path after traversing hops dangling junctions, capping cycles at realHops.
func followedFrom(path string, hops int) string {
	if real, err := Real(path); err == nil {
		return real
	}
	// Dangling junctions still redirect filesystem creation once their target directory reappears.
	if folder, _, ok := Joint(path); ok && hops < realHops {
		return followedFrom(folder, hops+1)
	}
	separators := "/" + string(filepath.Separator)
	volume := filepath.VolumeName(path)
	at := strings.LastIndexAny(path[len(volume):], separators)
	if at < 0 {
		return filepath.Clean(path)
	}
	at += len(volume)
	parent := path[:at]
	if strings.TrimRight(parent, separators) == volume {
		parent = volume + string(filepath.Separator)
	}
	if parent == path {
		return filepath.Clean(path)
	}
	return filepath.Join(followedFrom(parent, hops), path[at+1:])
}

// Inside reports whether Resolved(path) equals or lies beneath Resolved(root).
func Inside(path, root string) bool {
	return Within(Resolved(path), Resolved(root))
}

// Covers reports whether path equals or lies beneath root in any equivalent form (raw, resolved,
// or dangling creation target), using case-folded comparison and directory identity so
// case-insensitive volumes, 8.3 short names, bind mounts, and dangling links are handled accurately.
// Non-existent paths compare from their deepest existing ancestor directory. Links are resolved
// upfront without re-following during identity checks. Equivalent to Place(path).In(Place(root)),
// and callers testing multiple paths against one root can precompute Place(root) once.
func Covers(path, root string) bool {
	return Place(path).In(Place(root))
}

// absolute returns path made absolute and cleaned, or only cleaned when the working folder is unknown.
func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// ancestor is an existing entry at or above a path, with the part of the path below it, case folded.
type ancestor struct {
	info os.FileInfo
	rest string
}

// ancestors lists the existing entries from path up to its volume root, each read without following a link, with the rest of path
// below it, case folded. The walk stops at the volume root and never takes more steps than path has bytes.
func ancestors(path string) []ancestor {
	var out []ancestor
	for cur, steps := path, 0; steps <= len(path); steps++ {
		if info, err := os.Lstat(cur); err == nil {
			if rest, err := filepath.Rel(cur, path); err == nil {
				out = append(out, ancestor{info, FoldAll(rest)})
			}
		}
		up := filepath.Dir(cur)
		if up == cur {
			break
		}
		cur = up
	}
	return out
}

// Digest returns the lowercase hex SHA-256 digest of the file at path.
func Digest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CloseAll closes each file in files, ignoring errors.
func CloseAll(files ...*os.File) {
	for _, f := range files {
		f.Close()
	}
}
