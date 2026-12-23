package tools

import (
	"os"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const windows = runtime.GOOS == "windows"

// posixClean cleans a POSIX path while preserving a double-slash root (//).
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

// posixJoin joins base and p using POSIX rules where an absolute p overrides base.
func posixJoin(base, p string) string {
	if strings.HasPrefix(p, "/") || base == "" {
		return p
	}
	if strings.HasSuffix(base, "/") {
		return base + p
	}
	return base + "/" + p
}

// posixDirname returns the parent directory using POSIX slash rules while preserving root slashes.
func posixDirname(p string) string {
	i := strings.LastIndex(p, "/") + 1
	head := p[:i]
	if head != "" && strings.Trim(head, "/") != "" {
		head = strings.TrimRight(head, "/")
	}
	return head
}

// dirname returns the parent directory in host path style, preserving root slashes.
func dirname(p string) string {
	if windows {
		return filepath.Dir(p)
	}
	return posixDirname(p)
}

// basename returns the final path element in host path style, or "" after a trailing separator.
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

// join joins a directory and filename in host path style.
func join(dir, name string) string {
	if windows {
		return filepath.Join(dir, name)
	}
	return posixJoin(dir, name)
}

// dir returns the parent directory in host path style on host backends and POSIX style in sandboxes or remote environments.
func (o *ops) dir(p string) string {
	if o.host {
		return dirname(p)
	}
	return posixDirname(p)
}

// joinPath joins a directory and filename in host path style on host backends and POSIX style in sandboxes or remote environments.
func (o *ops) joinPath(dir, name string) string {
	if o.host {
		return join(dir, name)
	}
	return posixJoin(dir, name)
}

// splitEntry splits p into parent and leaf after trimming trailing separators and dot segments, without following symlinks.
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

// ext returns the lowercase extension (including dot) of the final path element, or "" if absent.
func ext(p string) string {
	return strings.ToLower(p[len(stem(p)):])
}

// stem returns p without the extension on its final path element.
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

// traverses reports whether p contains a ".." path segment.
func traverses(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// posixUnder reports whether POSIX path p equals or lies beneath root.
func posixUnder(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimRight(root, "/")+"/")
}

// ntNamespace reports whether p uses a Windows NT or device namespace prefix.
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

// ntRefusal returns a denial error if p uses an NT or device namespace prefix, or "" otherwise.
func ntRefusal(p, verb string) string {
	if !ntNamespace(p) {
		return ""
	}
	return verb + ` denied: '` + p + `' uses a Windows NT/device namespace prefix (\??\, \\.\, \\?\UNC\, or GLOBALROOT). These paths bypass ` +
		"normal path normalization and can trigger outbound SMB authentication (NTLM credential leak) merely by being resolved. Use a normal " +
		"absolute path instead."
}

// msysDrive matches a Git Bash drive path such as /c/Users, /cygdrive/c or /mnt/c, compiled on first use.
var msysDrive = lazyRegexp(`^/(?:(?:cygdrive|mnt)/)?([a-zA-Z])(/.*)?$`)

// nativeDrive matches a native Windows drive path such as C:\Users, compiled on first use.
var nativeDrive = lazyRegexp(`^([A-Za-z]):[\\/]?(.*)$`)

// msysToWindowsFor returns a Git Bash drive path in native Windows form when win is true, and other paths unchanged.
func msysToWindowsFor(p string, win bool) string {
	if !win || p == "" {
		return p
	}
	m := msysDrive().FindStringSubmatch(p)
	if m == nil {
		return p
	}
	tail := strings.ReplaceAll(m[2], "/", `\`)
	if tail == "" {
		tail = `\`
	}
	return strings.ToUpper(m[1]) + ":" + tail
}

// msysToWindows returns a Git Bash drive path in native Windows form on a Windows host, and other paths unchanged.
func msysToWindows(p string) string {
	return msysToWindowsFor(p, windows)
}

// bashPathFor returns a native Windows drive path in Git Bash form with forward slashes when win is true, and other paths unchanged.
func bashPathFor(p string, win bool) string {
	if !win || p == "" {
		return p
	}
	if m := nativeDrive().FindStringSubmatch(p); m != nil {
		p = "/" + strings.ToLower(m[1]) + "/" + strings.TrimLeft(strings.ReplaceAll(m[2], `\`, "/"), "/")
	}
	return strings.ReplaceAll(p, `\`, "/")
}

// bashPath returns a native Windows drive path in Git Bash form with forward slashes on a Windows host, and other paths unchanged.
func bashPath(p string) string {
	return bashPathFor(p, windows)
}

// hostTilde expands a leading ~ or ~user prefix on the host.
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

// resolve maps p to an absolute normalized path in the active backend view (expanding ~, resolving symlinks on host, and translating mounts in sandboxes).
func (o *ops) resolve(p string) string {
	if o.host {
		text := o.hostTilde(msysToWindows(p))
		if !filepath.IsAbs(text) {
			if o.base != "" {
				text = filepath.Join(o.base, text)
			} else if abs, err := filepath.Abs(text); err == nil {
				text = abs
			}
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

// resolveEntry resolves the parent directory of p while keeping the final path element unfollowed.
func (o *ops) resolveEntry(p string) string {
	if !o.host {
		if pather, ok := o.env.(shellPather); ok {
			p = pather.ShellPath(p)
		}
	}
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

// expand resolves ~ and mounted paths in p for command execution.
func (o *ops) expand(p string) string {
	if o.host {
		return o.hostTilde(p)
	}
	return o.sandboxPath(p)
}

// shellPather is an Environment whose shell takes paths in its own form, such as Git Bash on a Windows computer that is not this one.
type shellPather interface {
	ShellPath(path string) string
}

// windowsRemote reports whether the command environment runs on a remote Windows computer whose shell rewrites drive paths.
func (o *ops) windowsRemote() bool {
	if o.host {
		return false
	}
	pather, ok := o.env.(shellPather)
	return ok && pather.ShellPath("C:/") == "/c/"
}

// windowsTarget reports whether native CLI binaries in the target environment expect Windows drive paths.
func (o *ops) windowsTarget() bool {
	return windows && o.host || o.windowsRemote()
}

// sandboxPath translates host-mounted paths into the sandbox view and expands ~ inside the sandbox. A path for a shell that takes its
// own form, such as C:\Users\a for Git Bash on the user's Windows computer, is rewritten to that form first.
func (o *ops) sandboxPath(p string) string {
	if pather, ok := o.env.(shellPather); ok {
		p = pather.ShellPath(p)
	}
	host, mount := o.env.Mount()
	if translated := terminal.TranslateMounted(p, host, mount); translated != "" {
		return translated
	}
	if !strings.HasPrefix(p, "~") {
		return p
	}
	// A hosted agent's ~ is only the home its sandbox declared, never one learned by running a command or a ~user lookup.
	if o.hosted() {
		if home := o.env.SandboxHome(); home != "" && (p == "~" || strings.HasPrefix(p, "~/")) {
			return home + p[1:]
		}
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
	if !userName().MatchString(name) {
		return p
	}
	result := o.exec("echo ~"+name, "", 0)
	if out := strings.TrimSpace(result.output); result.code == 0 && out != "" && !strings.HasPrefix(out, "~") {
		return out + p[1+len(name):]
	}
	return p
}

// userName matches a user name that ~name expansion may pass to the shell, compiled on first use.
var userName = lazyRegexp(`^[a-zA-Z0-9._-]+$`)

// sandboxHome returns the sandbox user's home directory, querying $HOME once if not declared by the backend.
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

// hosted reports whether the profile is hosted for a tenant, so every path names a file in the agent's own sandbox.
func (o *ops) hosted() bool {
	_, ok := terminal.Hosted(o.cfg)
	return ok
}

// unresolvable returns why a hosted agent's path cannot be resolved in its sandbox, or "": a ~user path, a ~ path when the sandbox
// declared no home, or a relative path when the sandbox's working directory is not an absolute path. Nothing about a hosted path is
// learned from this computer, so such a path is refused before any file tool runs.
func (o *ops) unresolvable(paths ...string) string {
	if !o.hosted() {
		return ""
	}
	for _, p := range paths {
		switch {
		case strings.HasPrefix(p, "/"):
		case !strings.HasPrefix(p, "~"):
			if !strings.HasPrefix(o.base, "/") {
				return "Cannot resolve a relative path: the sandbox's working directory is not known. Pass an absolute path."
			}
		case p != "~" && !strings.HasPrefix(p, "~/"):
			return "Cannot resolve " + pathQuote(p) + " in the sandbox: '~user' paths are not supported. Pass an absolute path."
		case o.env.SandboxHome() == "":
			return "Cannot resolve " + pathQuote(p) + ": the sandbox declared no home directory. Pass an absolute path."
		}
	}
	return ""
}

// lexical returns raw cleaned without resolving it: ~ expanded on this computer when the files are its own, and only cleaned as a
// POSIX path in a sandbox, whose accounts and links are never looked up here.
func (o *ops) lexical(raw string) string {
	if o.host {
		return hostClean(o.hostTilde(raw))
	}
	if pather, ok := o.env.(shellPather); ok {
		raw = pather.ShellPath(raw)
	}
	return posixClean(raw)
}

// pathQuote quotes a path the way the refusal names it.
func pathQuote(p string) string { return "'" + strings.ReplaceAll(p, "'", `\'`) + "'" }

// escapesHome reports whether an unexpanded ~ path traverses above the home directory via "..".
func escapesHome(resolved string) bool {
	if !strings.HasPrefix(resolved, "~") {
		return false
	}
	_, tail, _ := strings.Cut(resolved, "/")
	return tail == ".." || strings.HasPrefix(tail, "../")
}
