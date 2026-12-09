// File system steps every part of icebath takes the same way: lock files, whole file writes, copies, and the questions asked of a path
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

// Writes data to path whole or not at all, through a temporary file beside it that is flushed and renamed over it, so a reader sees the
// old bytes or the new and a crash leaves one of them. The file gets perm, and its folder, made when missing, may be entered by whoever
// may read the file
func Write(path string, data []byte, perm os.FileMode) error {
	return write(path, data, perm, perm)
}

// Write that leaves an existing file its permission bits and its setgid bit, perm going to a new one
func Replace(path string, data []byte, perm os.FileMode) error {
	return Keep(path, data, perm, true)
}

// Write that leaves an existing file its mode: its permission bits and its setgid bit, which a home shared by a group sets, without the
// bits for others unless others keeps them, as a settings file of an install whose modes an administrator or a container decides keeps
// them. A new file gets perm. On Windows a mode holds only whether the file may be written
func Keep(path string, data []byte, perm os.FileMode, others bool) error {
	mode := perm
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode() & (fs.ModePerm | fs.ModeSetgid)
		if !others {
			mode &^= 0o007
		}
	}
	return write(path, data, mode, perm)
}

func write(path string, data []byte, perm, folder os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, folder.Perm()|folder.Perm()&0o444>>2); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), perm); err != nil && runtime.GOOS != "windows" {
		// The BSDs refuse setgid to a file of a group the writer is not in, where Linux drops the bit and keeps the rest
		if perm&fs.ModeSetgid == 0 || os.Chmod(f.Name(), perm&^fs.ModeSetgid) != nil {
			return err
		}
	}
	if err := Retry(func() error { return os.Rename(f.Name(), path) }); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// Runs a rename or removal again for about three seconds while another program, usually an antivirus scan on Windows, holds the file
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

// Copies a file's bytes, permission bits and modification time over dst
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

// Whether anything is at the path, through links
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Whether anything is at the path, a dangling link included
func Lexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Most links the way to what a path names may pass, as Go's own resolver counts them
const mostLinks = 255

// Whether the path is a link whose chain comes back to itself or runs past 255 links. The links of the path and of the folders on its way
// are followed one by one with os.Readlink, as the system follows them, so no error code of one system tells it: a .. after a link leads
// out of the folder the link led to, and a link counts each time the way passes it. Windows reads the .. of the path given by its text, as
// it reads every path it is given. A link to something there, a link to nothing and a path that is no link do not loop
func Loops(path string) bool {
	switch {
	case runtime.GOOS == "windows":
		abs, err := filepath.Abs(path)
		if err != nil {
			return false
		}
		path = abs
	case !filepath.IsAbs(path):
		// The working folder is put before a relative path as it is, never cleaned, so its .. is walked as the system walks it
		wd, err := os.Getwd()
		if err != nil {
			return false
		}
		path = wd + string(filepath.Separator) + path
	}
	separators := "/" + string(filepath.Separator)
	volume := filepath.VolumeName(path)
	// done is the part of the way walked, each link in it followed, and rest the names still to walk from it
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
		// A link, or a junction of Windows, which reads as irregular and which os.Readlink reads as a link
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
			// A drive with a path from its working folder, which only Windows writes
			if target, err = filepath.Abs(target); err != nil {
				return false
			}
		}
		switch {
		case filepath.IsAbs(target):
			root := filepath.VolumeName(target)
			done, target = root+string(filepath.Separator), target[len(root):]
		case target != "" && os.IsPathSeparator(target[0]):
			// A path from the root of the volume the link is on, which only Windows writes
			done = filepath.VolumeName(done) + string(filepath.Separator)
		}
		rest = target + string(filepath.Separator) + rest
	}
}

// Whether the path is a folder, through links
func IsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Whether the path is a regular file, through links
func IsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Path with a leading ~ standing for the user's home folder expanded, left as it is when there is no home
func ExpandHome(path string) string {
	home, _ := os.UserHomeDir()
	return Expand(path, home)
}

// Path with a leading ~ standing for the home folder given expanded, such as the HOME a profile or a child process is handed. Left as it is
// when home is empty
func Expand(path, home string) string {
	if home == "" || path != "~" && !strings.HasPrefix(path, "~/") && !(runtime.GOOS == "windows" && strings.HasPrefix(path, `~\`)) {
		return path
	}
	return home + path[1:]
}

// Path with a leading ~ standing for the home folder the HOME of an environment names expanded, such as a path a variable of a profile
// holds, the user's own when it names none
func ExpandFrom(path string, getenv func(name string) string) string {
	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		return Expand(path, home)
	}
	return ExpandHome(path)
}

// Path as a user reads it, the user's home folder at its start written ~, the path cleaned and left as it is outside the home folder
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

// Whether path is root or lies under it, both cleaned first
func Within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// Whether path lies under root, root itself not counted, both cleaned first
func Below(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// Path made whole against the working folder, cleaned, with the links of the part of it that is there followed and the rest of it as it
// is, so a file about to be made, or gone, is named where it is or was, and a .. after a link leads where the system leads it
func Resolved(path string) string {
	if !filepath.IsAbs(path) {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	return followed(path)
}

// Path as a user writes it, a leading ~ standing for the user's home folder, made whole with its links followed as Resolved follows them
func Written(path string) string {
	return Resolved(ExpandHome(path))
}

// Path with the links of the part of it that is there followed and the rest of it as it is: names are taken off its end as written,
// never cleaned away, until what is left is there
func followed(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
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
	return filepath.Join(followed(parent), path[at+1:])
}

// Whether the path is the root or lies under it once the links of both are followed as far as they are there, so neither .. nor a link
// leads out of it
func Inside(path, root string) bool {
	return Within(Resolved(path), Resolved(root))
}

// Hex sha256 of a file's bytes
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

// Closes every file, what a close says left unsaid, as the ends of pipes a started child no longer needs
func CloseAll(files ...*os.File) {
	for _, f := range files {
		f.Close()
	}
}
