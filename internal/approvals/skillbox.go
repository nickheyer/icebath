package approvals

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Sandbox path mapping for the skill lock. Every path stays in sandbox space while variables, relative names, cd, globs, and
// symlinks are resolved, and only disk reads and locked-skill comparisons map through the mounted host directories. Paths outside
// every mount belong only to the sandbox: they read as missing and writes to them cannot touch host files. Symlinks stored inside
// sandbox-only directories cannot be inspected from the host, so writes through them are caught by post-command seal verification.

// boxed holds sandbox mount metadata when the command does not run directly on the host.
type boxed struct {
	// Active sandbox mount map, or nil for host execution.
	box *terminal.Exposure
	// Candidate sandbox home directories used when the backend did not report Home: every directory at or above a mount, locked
	// skill, or skills record visible inside the sandbox.
	homes []string
	// Sandbox paths that reach each skills record, parallel to lockScope.records.
	shown [][]string
}

// hostOnlyEnv lists host path environment variables that must not leak into sandbox path resolution unless exported inside the sandbox.
var hostOnlyEnv = []string{"TMPDIR", "OLDPWD", "CDPATH", "PWD", "BASH_ENV", "ENV", "GIT_DIR", "GIT_WORK_TREE"}

// settle configures lockScope for either host execution (box == nil) or sandbox execution, resolving visible paths for locked skills
// and records and setting HOME and ICEBATH_HOME when not already set by exported session variables.
func (s *lockScope) settle(box *terminal.Exposure, exported map[string]string) {
	s.box = box
	for i := range s.locked {
		s.locked[i].seen = s.reaching(s.locked[i].root)
	}
	s.shown = nil
	for _, record := range s.records {
		s.shown = append(s.shown, s.reaching(record))
	}
	_, home := exported["HOME"]
	if box == nil {
		if !home {
			s.env["HOME"] = fsx.ExpandHome("~")
		}
		s.env["ICEBATH_HOME"] = s.home
		return
	}
	// Drop host-only path variables so host TMPDIR, OLDPWD, CDPATH, and startup paths never steer sandbox resolution.
	for _, name := range hostOnlyEnv {
		if _, own := exported[name]; !own {
			delete(s.env, name)
		}
	}
	if _, own := exported["ICEBATH_HOME"]; !own {
		delete(s.env, "ICEBATH_HOME")
		if names := box.Seen(s.home); len(names) > 0 {
			s.env["ICEBATH_HOME"] = names[0]
		}
	}
	switch {
	case home:
	case box.Home != "":
		s.env["HOME"] = box.Home
	default:
		delete(s.env, "HOME")
		var guesses []string
		climb := func(from string) {
			for at := from; ; at = path.Dir(at) {
				if !slices.Contains(guesses, at) {
					guesses = append(guesses, at)
				}
				if at == "/" || at == "." {
					return
				}
			}
		}
		for _, m := range box.Mounts {
			climb(m.Sandbox)
		}
		for _, l := range s.locked {
			for _, name := range l.seen {
				climb(name)
			}
		}
		for _, names := range s.shown {
			for _, name := range names {
				climb(name)
			}
		}
		if len(guesses) == 1 {
			s.env["HOME"] = guesses[0]
		} else {
			s.homes = guesses
		}
	}
}

// reaching returns every path the command can use to reach host path host: host itself locally, or in a sandbox its visible mount
// paths (or any mount rooted inside host).
func (s *lockScope) reaching(host string) []string {
	if s.box == nil {
		return []string{host}
	}
	names := s.box.Seen(host)
	if len(names) > 0 {
		return names
	}
	resolved := fsx.Resolved(host)
	for _, m := range s.box.Mounts {
		if fsx.Within(fsx.Resolved(m.Host), resolved) {
			names = append(names, m.Sandbox)
		}
	}
	return names
}

// sep returns "/" inside a sandbox so POSIX paths keep forward slashes even on Windows hosts, and os.PathSeparator locally.
func (s *lockScope) sep() string {
	if s.box != nil {
		return "/"
	}
	return string(os.PathSeparator)
}

// fromRootPath reports whether p is an absolute path in the command's environment.
func (s *lockScope) fromRootPath(p string) bool {
	if s.box != nil {
		return strings.HasPrefix(filepath.ToSlash(p), "/")
	}
	return fromRoot(p)
}

// joinPath joins form onto dir without cleaning .. segments so symlink resolution stays faithful to kernel path walks.
func (s *lockScope) joinPath(dir, form string) string {
	if s.box == nil {
		return joined(dir, form)
	}
	form = filepath.ToSlash(form)
	if strings.HasPrefix(form, "/") {
		return form
	}
	dir = filepath.ToSlash(dir)
	if strings.HasSuffix(dir, "/") {
		return dir + form
	}
	return dir + "/" + form
}

// joinSlash joins a slash-separated archive or relative path onto at using the command environment's path conventions.
func (s *lockScope) joinSlash(at, name string) string {
	if s.box != nil {
		return s.joinPath(at, name)
	}
	return joined(at, filepath.FromSlash(name))
}

// joinClean cleans and joins a and b in POSIX style for sandboxes or host style locally.
func (s *lockScope) joinClean(a, b string) string {
	if s.box != nil {
		return path.Join(filepath.ToSlash(a), filepath.ToSlash(b))
	}
	return filepath.Join(a, b)
}

// cleanPath cleans p in POSIX style for sandboxes or host style locally.
func (s *lockScope) cleanPath(p string) string {
	if s.box != nil {
		return path.Clean(filepath.ToSlash(p))
	}
	return filepath.Clean(p)
}

// dirPath returns the parent directory of p in POSIX style for sandboxes or host style locally.
func (s *lockScope) dirPath(p string) string {
	if s.box != nil {
		return path.Dir(filepath.ToSlash(p))
	}
	return filepath.Dir(p)
}

// cutPath splits p at its last path separator without cleaning either side, keeping POSIX root "/" inside sandboxes.
func (s *lockScope) cutPath(p string) (parent, name string) {
	if s.box == nil {
		return cut(p)
	}
	p = strings.TrimRight(filepath.ToSlash(p), "/")
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", p
	}
	if i == 0 {
		return "/", p[1:]
	}
	return p[:i], p[i+1:]
}

// withinPath reports whether child equals or lies underneath parent in the command's path space.
func (s *lockScope) withinPath(child, parent string) bool {
	if s.box == nil {
		return fsx.Within(child, parent)
	}
	c, p := path.Clean(filepath.ToSlash(child)), path.Clean(filepath.ToSlash(parent))
	return c == p || p == "/" || strings.HasPrefix(c, p+"/")
}

// relPath returns target relative to base when target lies at or beneath base, or false otherwise.
func (s *lockScope) relPath(base, target string) (string, bool) {
	if s.box == nil {
		rel, err := filepath.Rel(base, target)
		return rel, err == nil && filepath.IsLocal(rel)
	}
	b, t := path.Clean(filepath.ToSlash(base)), path.Clean(filepath.ToSlash(target))
	if t == b {
		return ".", true
	}
	if b == "/" {
		if strings.HasPrefix(t, "/") {
			return strings.TrimPrefix(t, "/"), true
		}
		return "", false
	}
	if rest, ok := strings.CutPrefix(t, b+"/"); ok {
		return rest, true
	}
	return "", false
}

// fileIn joins name onto dir using the command environment's path separator.
func (s *lockScope) fileIn(dir, name string) string {
	return s.joinClean(dir, name)
}

// probe returns a target path inside a locked skill (or a skills record when no skill is locked) in the command's path space,
// passed to find or xargs probes to test whether the invoked command writes its argument.
func (s *lockScope) probe() string {
	for _, l := range s.locked {
		if len(l.seen) > 0 {
			return s.fileIn(l.seen[0], "SKILL.md")
		}
	}
	for _, names := range s.shown {
		if len(names) > 0 {
			return names[0]
		}
	}
	if len(s.locked) > 0 {
		return filepath.Join(s.locked[0].root, "SKILL.md")
	}
	return s.records[0]
}

// homed replaces $ICEBATH_HOME and ~ in inline script text with the known profile and home paths for the command environment.
func (s *lockScope) homed(code string) string {
	profile, home := s.home, fsx.ExpandHome("~")
	if s.box != nil {
		profile, home = s.env["ICEBATH_HOME"], s.env["HOME"]
	}
	if profile != "" {
		code = strings.ReplaceAll(code, "$ICEBATH_HOME", profile)
	}
	if home != "" {
		code = strings.ReplaceAll(code, "~", home)
	}
	return code
}

// start normalizes the command's starting directory: made absolute locally, or kept as a rooted POSIX path in a sandbox.
func (s *lockScope) start(dir string) string {
	switch {
	case s.box == nil:
		return absolute(dir)
	case s.fromRootPath(dir):
		return filepath.ToSlash(dir)
	}
	return ""
}

// hosts maps path to the host paths it reaches for comparison against locked skills and records. In a sandbox, symlinks are
// resolved in sandbox space first, unmounted paths return nil, and below=true includes host roots for mounts nested under path.
func (s *lockScope) hosts(p string, below bool) []string {
	if s.box == nil {
		return []string{p}
	}
	through := s.virtual(p)
	var out []string
	if host := s.box.Host(through); host != "" {
		out = append(out, host)
	}
	if below {
		out = append(out, s.box.Below(through)...)
	}
	return out
}

// link returns the symlink target at p (assuming parent symlinks are already resolved).
func (s *lockScope) link(p string) (string, bool) {
	if s.box != nil {
		text, err := s.box.Readlink(p)
		return text, err == nil
	}
	if info, err := os.Lstat(p); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	text, err := os.Readlink(p)
	return text, err == nil
}

// lstat returns metadata for p without following a trailing symlink.
func (s *lockScope) lstat(p string) (os.FileInfo, error) {
	if s.box == nil {
		return os.Lstat(p)
	}
	parent, name := s.cutPath(p)
	if parent == "" || name == "." || name == ".." {
		return s.box.Lstat(s.virtual(p))
	}
	return s.box.Lstat(s.joinPath(s.virtual(parent), name))
}

// stat returns metadata for p after following all symlinks.
func (s *lockScope) stat(p string) (os.FileInfo, error) {
	if s.box == nil {
		return os.Stat(p)
	}
	return s.box.Lstat(s.virtual(p))
}

// readDir lists entries in directory p as seen by the command's environment.
func (s *lockScope) readDir(p string) ([]os.DirEntry, error) {
	if s.box == nil {
		return os.ReadDir(p)
	}
	return s.box.ReadDir(s.virtual(p))
}

// inspect returns file identity metadata for p after following all symlinks.
func (s *lockScope) inspect(p string) (fsx.Node, error) {
	if s.box == nil {
		return fsx.Inspect(fsx.Resolved(p))
	}
	host := s.box.Host(s.virtual(p))
	if host == "" {
		return fsx.Node{}, &fs.PathError{Op: "lstat", Path: p, Err: fs.ErrNotExist}
	}
	return fsx.Inspect(host)
}

// resolved returns p with symlinks followed in the command's environment.
func (s *lockScope) resolved(p string) string {
	if s.box == nil {
		return fsx.Resolved(p)
	}
	return s.virtual(p)
}

// onDisk maps p to the host file path to open, or returns "" if p is an unmounted sandbox path.
func (s *lockScope) onDisk(p string) string {
	if s.box == nil {
		return p
	}
	return s.box.Host(s.virtual(p))
}

// temp returns the default temporary directory when TMPDIR is unset.
func (s *lockScope) temp() string {
	if s.box == nil {
		return os.TempDir()
	}
	return s.box.Temp
}

// matched expands glob pattern beneath sandbox directory base segment by segment, skipping hidden entries unless the pattern starts
// with a dot, and keeping POSIX slash separators on every host OS.
func (s *lockScope) matched(base, pattern string) []string {
	found := []string{strings.TrimRight(filepath.ToSlash(base), "/")}
	for _, part := range strings.FieldsFunc(pattern, func(r rune) bool { return r == '/' || r == os.PathSeparator }) {
		var next []string
		for _, dir := range found {
			if !strings.ContainsAny(part, "*?[") {
				next = append(next, dir+"/"+part)
				continue
			}
			entries, err := s.readDir(dir + "/")
			if err != nil {
				continue
			}
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, ".") && !strings.HasPrefix(part, ".") {
					continue
				}
				if ok, err := path.Match(part, name); ok && err == nil {
					next = append(next, dir+"/"+name)
				}
			}
		}
		found = next
	}
	return slices.DeleteFunc(found, func(match string) bool {
		_, err := s.lstat(match)
		return err != nil
	})
}

// homeDirs returns the candidate directories for ~: HOME if known, the host home locally, or all candidate sandbox homes otherwise.
func (s *lockScope) homeDirs() []string {
	switch home := s.env["HOME"]; {
	case home != "":
		return []string{home}
	case s.box == nil:
		return []string{fsx.ExpandHome("~")}
	}
	return s.homes
}

// sandboxUsers returns candidate home directories for ~name inside a sandbox where host user lookup does not apply.
func (s *lockScope) sandboxUsers(name string) []string {
	for i, r := range name {
		letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_'
		if !letter && (i == 0 || !(r >= '0' && r <= '9' || r == '-' || r == '.')) {
			return nil
		}
	}
	out := []string{"/home/" + name}
	if name == "root" {
		out = append(out, "/root")
	}
	if home := filepath.ToSlash(s.env["HOME"]); home != "" && path.Base(home) == name && !slices.Contains(out, home) {
		out = append(out, home)
	}
	return out
}
