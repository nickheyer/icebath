package tools

import (
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const windows = runtime.GOOS == "windows"

// posixClean cleans a POSIX path and keeps exactly two leading slashes, which POSIX allows.
func posixClean(p string) string {
	if p == "" {
		return "."
	}
	if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
		return "/" + path.Clean(p[1:])
	}
	return path.Clean(p)
}

// hostClean cleans a path in this machine's style.
func hostClean(p string) string {
	if windows {
		return filepath.Clean(p)
	}
	return posixClean(p)
}

// POSIX join where an absolute part replaces the base
func posixJoin(base, p string) string {
	if strings.HasPrefix(p, "/") || base == "" {
		return p
	}
	if strings.HasSuffix(base, "/") {
		return base + p
	}
	return base + "/" + p
}

// dirname returns the parent folder in this machine's path style, and keeps a root of slashes intact.
func dirname(p string) string {
	if windows {
		return filepath.Dir(p)
	}
	i := strings.LastIndex(p, "/") + 1
	head := p[:i]
	if head != "" && strings.Trim(head, "/") != "" {
		head = strings.TrimRight(head, "/")
	}
	return head
}

// basename returns the last element after the final separator in this machine's path style. A trailing separator returns "".
func basename(p string) string {
	cut := strings.LastIndexByte(p, '/')
	if windows {
		cut = strings.LastIndexAny(p, `/\`)
		if cut < 0 && len(p) >= 2 && p[1] == ':' {
			cut = 1
		}
	}
	return p[cut+1:]
}

// join joins a folder and a name in this machine's path style.
func join(dir, name string) string {
	if windows {
		return filepath.Join(dir, name)
	}
	return posixJoin(dir, name)
}

// splitEntry returns a path's parent and last element without trailing separators and dots, for an entry with a link that must not be
// followed.
func splitEntry(p string) (string, string) {
	volume := filepath.VolumeName(p)
	tail := p[len(volume):]
	separators := "/"
	if windows {
		separators = `\/`
	}
	trimmed := strings.TrimRight(tail, separators)
	if trimmed == "" && tail != "" {
		trimmed = tail[:1]
	}
	parent, leaf := filepath.Split(volume + trimmed)
	if leaf == "." && parent != "" {
		return splitEntry(parent)
	}
	return parent, leaf
}

// ext returns the last element's lower case extension with its dot. A name without a dot after its leading dots returns "".
func ext(p string) string {
	return strings.ToLower(p[len(stem(p)):])
}

// stem returns the path without its last element's extension.
func stem(p string) string {
	sep := strings.LastIndex(p, "/")
	if windows {
		sep = max(sep, strings.LastIndex(p, `\`))
	}
	if dot := strings.LastIndex(p, "."); dot > sep && strings.Trim(p[sep+1:dot], ".") != "" {
		return p[:dot]
	}
	return p
}

// Whether a path climbs with a .. element
func traverses(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// Whether a POSIX path is the root or under it
func posixUnder(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimRight(root, "/")+"/")
}

// Whether a raw path is in the Windows NT or device namespace, which skips path normalization
func ntNamespace(p string) bool {
	s := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(s, `\??\`) || strings.HasPrefix(s, `\\.\`) {
		return true
	}
	if rest, ok := strings.CutPrefix(s, `\\?\`); ok {
		upper := strings.ToUpper(rest)
		return strings.HasPrefix(upper, `UNC\`) || strings.HasPrefix(upper, `GLOBALROOT\`)
	}
	return false
}

// ntRefusal refuses an NT or device namespace path for the verb. Any other path returns "".
func ntRefusal(p, verb string) string {
	if !ntNamespace(p) {
		return ""
	}
	return verb + ` denied: '` + p + `' uses a Windows NT/device namespace prefix (\??\, \\.\, \\?\UNC\, or GLOBALROOT). These paths bypass ` +
		"normal path normalization and can trigger outbound SMB authentication (NTLM credential leak) merely by being resolved. Use a normal " +
		"absolute path instead."
}

var msysDrive = regexp.MustCompile(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])(/.*)?$`)

var nativeDrive = regexp.MustCompile(`^([A-Za-z]):[\\/]?(.*)$`)

// msysToWindows returns a Git Bash drive path in native Windows form, and other paths unchanged.
func msysToWindows(p string) string {
	if !windows || p == "" {
		return p
	}
	m := msysDrive.FindStringSubmatch(p)
	if m == nil {
		return p
	}
	tail := strings.ReplaceAll(m[2], "/", `\`)
	if tail == "" {
		tail = `\`
	}
	return strings.ToUpper(m[1]) + ":" + tail
}

// bashPath returns a native Windows drive path in Git Bash form with forward slashes, and other paths unchanged.
func bashPath(p string) string {
	if !windows || p == "" {
		return p
	}
	if m := nativeDrive.FindStringSubmatch(p); m != nil {
		p = "/" + strings.ToLower(m[1]) + "/" + strings.TrimLeft(strings.ReplaceAll(m[2], `\`, "/"), "/")
	}
	return strings.ReplaceAll(p, `\`, "/")
}

// hostTilde expands a leading ~ with the profile's command home, otherwise the user's home, and ~name with that user's home.
func (o *ops) hostTilde(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	name, tail := p[1:], ""
	if i := strings.IndexAny(name, `/\`); i >= 0 {
		name, tail = name[:i], name[i:]
	}
	if name != "" {
		if u, err := user.Lookup(name); err == nil && u.HomeDir != "" {
			return strings.TrimRight(u.HomeDir, "/") + tail
		}
		return p
	}
	home := o.r.terminal.ChildEnv(o.cfg, nil)["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return p
	}
	return strings.TrimRight(home, `/\`) + tail
}

// resolve returns the path in the session's command view: locally with ~ expanded and links resolved, and in a sandbox with a mounted
// host path at its sandbox location and ~ as the sandbox user's home. A relative path is joined to the commands' working folder.
func (o *ops) resolve(p string) string {
	if o.host {
		text := o.hostTilde(msysToWindows(p))
		if !filepath.IsAbs(text) {
			text = filepath.Join(o.base, text)
		}
		if windows {
			return filepath.Clean(text)
		}
		return fsx.Resolved(text)
	}
	text := o.sandboxPath(p)
	if !strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "~") {
		text = posixJoin(o.base, text)
	}
	if !strings.HasPrefix(text, "~") {
		return posixClean(text)
	}
	head, tail, _ := strings.Cut(text, "/")
	if tail = posixClean(tail); tail == "." {
		return head
	}
	return head + "/" + tail
}

// resolveEntry returns the entry's own path: its folder resolved, and its last element kept even when it is a link.
func (o *ops) resolveEntry(p string) string {
	parent, name := splitEntry(p)
	if name == "" || name == "." || name == ".." || parent == "" && strings.HasPrefix(name, "~") {
		return o.resolve(p)
	}
	if parent == "" {
		parent = "."
	}
	base := o.resolve(parent)
	if !o.host {
		return posixJoin(strings.TrimSuffix(base, "/")+"/", name)
	}
	return filepath.Join(base, name)
}

// expand returns the path in the environment's command format: locally with ~ expanded, and in a sandbox through sandboxPath.
func (o *ops) expand(p string) string {
	if o.host {
		return o.hostTilde(p)
	}
	return o.sandboxPath(p)
}

// A sandbox path with a host path under the mounted folder moved to where the sandbox sees it, and ~ expanded inside the sandbox
func (o *ops) sandboxPath(p string) string {
	host, mount := o.env.Mount()
	if translated := terminal.TranslateMounted(p, host, mount); translated != "" {
		return translated
	}
	if !strings.HasPrefix(p, "~") {
		return p
	}
	name := p[1:]
	if i := strings.Index(name, "/"); i >= 0 {
		name = name[:i]
	}
	if name == "" {
		if home := o.sandboxHome(); home != "" {
			return home + p[1:]
		}
		return p
	}
	if !userName.MatchString(name) {
		return p
	}
	result := o.exec("echo ~"+name, "", 0)
	if out := strings.TrimSpace(result.output); result.code == 0 && out != "" && !strings.HasPrefix(out, "~") {
		return out + p[1+len(name):]
	}
	return p
}

var userName = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// sandboxHome returns the sandbox user's home: its backend's declared home, otherwise $HOME inside the sandbox, asked once.
func (o *ops) sandboxHome() string {
	if home := o.env.SandboxHome(); home != "" {
		return home
	}
	return o.cache.home(func() string {
		result := o.exec("echo $HOME", "", 0)
		if home := strings.TrimSpace(result.output); result.code == 0 && strings.HasPrefix(home, "/") {
			return home
		}
		return ""
	})
}

// escapesHome reports whether a sandbox path that still starts with ~ climbs above its home.
func escapesHome(resolved string) bool {
	if !strings.HasPrefix(resolved, "~") {
		return false
	}
	_, tail, _ := strings.Cut(resolved, "/")
	return tail == ".." || strings.HasPrefix(tail, "../")
}
