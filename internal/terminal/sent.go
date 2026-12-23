package terminal

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// System and home directories excluded from host delivery in addition to credential locations (config.Secrets), since user config
// directories often store tokens. System paths include resolved targets behind common symlinks (/var/run -> /run on Linux; /etc and
// /var under /private on macOS, where root's home is /var/root) because paths are checked again after resolving symlinks.
var (
	KeptFolders = []string{"/etc", "/proc", "/sys", "/dev", "/root", "/boot", "/var/log", "/var/lib", "/var/run", "/run", "/var/root",
		"/private/etc", "/private/var/log", "/private/var/lib", "/private/var/run", "/private/var/root"}
	KeptHome = []string{".config"}
)

// Reasons a sandbox file path cannot be fetched to the host.
const (
	// UnsentPartial indicates a relative path or an unexpanded ~ without a known sandbox home.
	UnsentPartial = "partial"
	// UnsentMissing indicates the file does not exist.
	UnsentMissing = "missing"
	// UnsentStopped indicates no active sandbox exists for the session.
	UnsentStopped = "stopped"
	// UnsentStrict indicates strict sending is enabled and blocks reading from sandboxes.
	UnsentStrict = "strict"
	// UnsentKept indicates the path or its symlink target is inside a restricted directory.
	UnsentKept = "kept"
	// UnsentUnread indicates the file could not be read from the sandbox.
	UnsentUnread = "unread"
)

// Unsent describes why a sandbox file path was not fetched.
type Unsent struct {
	// Reason code (one of the Unsent* constants).
	Kind string
	// Underlying backend or filesystem error detail, if any.
	Reason string
}

// Withheld reports whether p lies inside a restricted system or profile directory, matches a credential path in secrets, or targets a
// settings folder inside the sandbox home. Profile paths under ~ (Backend.Home) resolve against the sandbox home. When the sandbox home is
// unknown, credential paths, settings folders, and ~ profile paths match anywhere, and a profile path equal to ~ withholds every path.
func Withheld(secrets config.Secrets, p, home, profile string) bool {
	under := func(root string) bool {
		root = strings.TrimSuffix(root, "/")
		return root != "" && (p == root || strings.HasPrefix(p, root+"/"))
	}
	if !strings.HasPrefix(p, "/") {
		return true
	}
	home = strings.TrimSuffix(home, "/")
	if folder, placed := rooted(profile, home); placed {
		if under(folder) {
			return true
		}
	} else {
		_, below, _ := strings.Cut(profile, "/")
		if below = strings.Trim(path.Clean("/"+below), "/"); below == "" || strings.Contains(p+"/", "/"+below+"/") {
			return true
		}
	}
	for _, folder := range KeptFolders {
		if folder != home && under(folder) && !(home != "" && strings.HasPrefix(home, folder+"/") && under(home)) {
			return true
		}
	}
	if home != "" {
		return secrets.Under(p, home) || slices.ContainsFunc(KeptHome, func(kept string) bool { return under(path.Join(home, kept)) })
	}
	padded := p + "/"
	return secrets.Marked(p) || slices.ContainsFunc(KeptHome, func(kept string) bool { return strings.Contains(padded, "/"+kept+"/") })
}

// rooted returns folder, a sandbox folder a backend declares, as a path to compare with absolute paths: one under ~ is placed in home,
// the sandbox user's home without a trailing slash. It reports false when a folder under ~ cannot be placed, because home is unknown or
// the folder is in another account's home.
func rooted(folder, home string) (string, bool) {
	below, tilde := strings.CutPrefix(folder, "~")
	switch {
	case !tilde:
		return folder, true
	case home == "" || below != "" && !strings.HasPrefix(below, "/"):
		return "", false
	}
	return path.Clean(home + "/" + below), true
}

// sandboxHome returns the sandbox user's home without a trailing slash, from the running environment or else from what a stopped sandbox
// keeps.
func (l *Lease) sandboxHome() string {
	switch {
	case l.Env != nil:
		return strings.TrimSuffix(l.Env.SandboxHome(), "/")
	case l.stopped != nil:
		return strings.TrimSuffix(l.stopped.home, "/")
	}
	return ""
}

// Hosted returns the file on this computer that at, a clean absolute path in the lease's sandbox, stands for when it lies in a media cache
// folder (CacheDirs) of the profile's sandbox folder (Backend.ProfileHome), placing a folder declared under ~ in the sandbox home, so the
// path a command shows for a cached file reads the same file as the path tools hand out. Hosted returns empty when at lies anywhere else.
func (l *Lease) Hosted(at string) string {
	folder, placed := rooted(l.Backend.ProfileHome(l.cfg), l.sandboxHome())
	if folder = strings.TrimSuffix(folder, "/"); !placed || folder == "" {
		return ""
	}
	return cached(l.cfg.ProfileDir(l.cfg.Profile()), folder, at)
}

// Resolved returns at, a clean absolute path in the lease's sandbox, with its symbolic links resolved by the sandbox, or empty when the
// sandbox cannot resolve it, and reports whether at or the resolved path is withheld (Withheld, with Backend.Home as the profile folder).
// The resolved path is also checked against the sandbox home and the profile folder the way the sandbox resolves them, so a link cannot
// carry a credential out through a home or profile folder that is itself a link. A lease without a running sandbox resolves nothing.
func (l *Lease) Resolved(ctx context.Context, secrets config.Secrets, at string) (real string, kept bool) {
	home, profile := l.sandboxHome(), l.Backend.Home
	if Withheld(secrets, at, home, profile) {
		return "", true
	}
	if l.Env == nil {
		return "", false
	}
	if real = l.Env.FetchRealpath(ctx, at); real == "" {
		return "", false
	}
	if home != "" {
		if found := strings.TrimSuffix(l.Env.FetchRealpath(ctx, home), "/"); found != "" {
			home = found
		}
	}
	if folder, placed := rooted(profile, home); placed && folder != "" {
		profile = folder
		if found := l.Env.FetchRealpath(ctx, folder); found != "" {
			profile = found
		}
	}
	return real, Withheld(secrets, real, home, profile)
}

// Leased lazily acquires the session's active sandbox lease on the first held call and returns a release function. held returns nil if
// there is no session, no sandbox, or folder returns an error. When the session's sandbox is not running but keeps folders on this
// computer (a persistent container's /root and /workspace, the host working folder mounted into it), held returns a lease without an
// environment, which Fetched reads those folders through, so a file a reply names there is still delivered.
func (t *Terminal) Leased(cfg *config.Config, session string, folder func() (string, error)) (held func() *Lease, release func()) {
	var lease *Lease
	asked := false
	held = func() *Lease {
		if asked || session == "" {
			return lease
		}
		asked = true
		dir, err := folder()
		if err != nil {
			return nil
		}
		if lease = t.Held(cfg, session, dir); lease == nil {
			lease = t.stoppedLease(cfg, session, dir)
		}
		return lease
	}
	release = func() {
		if lease != nil {
			lease.Release()
		}
	}
	return held, release
}

// Fetched resolves named to a host file path, copying from the sandbox into the media cache if needed (up to limit bytes).
// Returns an Unsent reason if blocked, missing, or unreadable.
func (t *Terminal) Fetched(ctx context.Context, cfg *config.Config, sandbox func() *Lease, named string, strict bool,
	limit int) (string, *Unsent) {
	if host := t.Hosted(cfg, named); host != "" {
		if fsx.IsFile(host) {
			return host, nil
		}
		return "", &Unsent{Kind: UnsentMissing}
	}
	lease := sandbox()
	switch {
	case lease == nil:
		return "", &Unsent{Kind: UnsentStopped}
	case lease.Env == nil:
		return keptFile(lease, named, strict)
	}
	home := lease.sandboxHome()
	at := named
	if at == "~" || strings.HasPrefix(at, "~/") {
		if home == "" {
			return "", &Unsent{Kind: UnsentPartial}
		}
		at = home + at[1:]
	}
	if !strings.HasPrefix(at, "/") {
		return "", &Unsent{Kind: UnsentPartial}
	}
	at = path.Clean(at)
	// The profile's media cache files are read from this computer, where they live, whichever form of the sandbox path is named.
	if host := lease.Hosted(at); host != "" {
		if fsx.IsFile(host) {
			return host, nil
		}
		return "", &Unsent{Kind: UnsentMissing}
	}
	// Files inside the shared mount directory are already accessible on the host.
	if shared, mount := lease.Env.Mount(); shared != "" {
		if host := Unmounted(at, shared, mount); host != "" && fsx.IsFile(host) {
			return host, nil
		}
	}
	// Strict mode blocks copying files directly from sandboxes.
	if strict {
		return "", &Unsent{Kind: UnsentStrict}
	}
	// Symlinks are resolved before the restricted paths are checked again, so links cannot bypass Withheld.
	real, kept := lease.Resolved(ctx, cfg.Secrets(), at)
	switch {
	case kept:
		return "", &Unsent{Kind: UnsentKept}
	case real == "":
		return "", &Unsent{Kind: UnsentMissing}
	}
	scratch, err := os.CreateTemp(Scratch(cfg.ProfileDir(cfg.Profile())), "icebath-sent-*")
	if err != nil {
		return "", &Unsent{Kind: UnsentUnread, Reason: err.Error()}
	}
	scratch.Close()
	defer os.Remove(scratch.Name())
	if err := lease.Env.FetchFile(ctx, real, scratch.Name(), limit); err != nil {
		if refused, ok := errors.AsType[*FetchError](err); ok {
			return "", &Unsent{Kind: UnsentUnread, Reason: refused.Reason}
		}
		return "", &Unsent{Kind: UnsentUnread, Reason: err.Error()}
	}
	body, err := os.Open(scratch.Name())
	if err != nil {
		return "", &Unsent{Kind: UnsentUnread, Reason: err.Error()}
	}
	defer body.Close()
	saved, err := mediacache.Keep(cfg, mediacache.Source{Name: path.Base(real)}, body, 0)
	if err != nil {
		return "", &Unsent{Kind: UnsentUnread, Reason: err.Error()}
	}
	return saved.Path, nil
}

// stoppedSandbox is what a session's sandbox keeps on this computer while it is not running.
type stoppedSandbox struct {
	// Folders on this computer holding sandbox folders, best candidate first.
	binds []Mount
	// The sandbox user's home, which ~ names.
	home string
	// The host working folder mounted into the sandbox and its sandbox path, or empty.
	host, mount string
}

// stoppedLease returns an environment-less lease describing the folders session's stopped sandbox keeps on this computer, or nil when it
// keeps none. A hosted profile's sandbox files never live on this computer.
func (t *Terminal) stoppedLease(cfg *config.Config, session, dir string) *Lease {
	backend, err := t.Configured(cfg)
	if err != nil {
		return nil
	}
	if _, hosted := Hosted(cfg); hosted {
		return nil
	}
	s := &stoppedSandbox{}
	if backend.Kept != nil {
		key, _ := t.key(cfg, backend, session, dir)
		s.binds, s.home = backend.Kept(cfg, key)
	}
	if backend.Mount != nil && dir != "" {
		s.host, s.mount = backend.Mount(cfg, dir)
	}
	if len(s.binds) == 0 && s.host == "" {
		return nil
	}
	return &Lease{Backend: backend, t: t, cfg: cfg, session: session, stopped: s}
}

// keptFile resolves named, a path inside a stopped sandbox, to a readable file in the folder on this computer that keeps it: the host
// working folder mounted into the sandbox first, then the sandbox's own kept folders. The restricted folders stay refused, strict sending
// still refuses copying out of the sandbox's own folders, and a link that leaves a kept folder is never followed.
func keptFile(lease *Lease, named string, strict bool) (string, *Unsent) {
	s := lease.stopped
	if s == nil {
		return "", &Unsent{Kind: UnsentStopped}
	}
	home := strings.TrimSuffix(s.home, "/")
	at := named
	if at == "~" || strings.HasPrefix(at, "~/") {
		if home == "" {
			return "", &Unsent{Kind: UnsentPartial}
		}
		at = home + at[1:]
	}
	if !strings.HasPrefix(at, "/") {
		return "", &Unsent{Kind: UnsentPartial}
	}
	at = path.Clean(at)
	if host := lease.Hosted(at); host != "" {
		if fsx.IsFile(host) {
			return host, nil
		}
		return "", &Unsent{Kind: UnsentMissing}
	}
	if host := Unmounted(at, s.host, s.mount); host != "" && fsx.IsFile(host) {
		return host, nil
	}
	if strict {
		return "", &Unsent{Kind: UnsentStrict}
	}
	if Withheld(lease.cfg.Secrets(), at, home, lease.Backend.Home) {
		return "", &Unsent{Kind: UnsentKept}
	}
	for _, b := range s.binds {
		root := strings.TrimSuffix(b.Sandbox, "/")
		if root == "" || at != root && !strings.HasPrefix(at, root+"/") {
			continue
		}
		top, err := fsx.Real(b.Host)
		if err != nil {
			continue
		}
		real, err := fsx.Real(filepath.Join(top, filepath.FromSlash(strings.TrimPrefix(at, root))))
		if err != nil {
			continue
		}
		if !fsx.Below(real, top) {
			return "", &Unsent{Kind: UnsentKept}
		}
		rel, err := filepath.Rel(top, real)
		if err != nil || Withheld(lease.cfg.Secrets(), root+"/"+filepath.ToSlash(rel), home, lease.Backend.Home) {
			return "", &Unsent{Kind: UnsentKept}
		}
		if !fsx.IsFile(real) {
			continue
		}
		file, err := os.Open(real)
		if err != nil {
			// A file the sandbox's root user left private is handed back only while the sandbox runs.
			return "", &Unsent{Kind: UnsentStopped}
		}
		file.Close()
		return real, nil
	}
	return "", &Unsent{Kind: UnsentStopped}
}
