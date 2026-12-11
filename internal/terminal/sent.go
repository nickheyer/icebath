package terminal

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// System folders and home folders excluded from host delivery beyond the credential locations (config.Secrets): a home's settings folder
// holds many tools' tokens.
var (
	KeptFolders = []string{"/etc", "/proc", "/sys", "/dev", "/root", "/boot", "/var/log", "/var/lib", "/var/run"}
	KeptHome    = []string{".config"}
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

// Withheld reports whether p is inside a restricted system or profile directory, or is a credential location of secrets or a settings
// folder of the sandbox home. When the sandbox home is unknown, credential locations and settings folders are matched wherever they sit.
func Withheld(secrets config.Secrets, p, home, profile string) bool {
	under := func(root string) bool {
		root = strings.TrimSuffix(root, "/")
		return root != "" && (p == root || strings.HasPrefix(p, root+"/"))
	}
	if !strings.HasPrefix(p, "/") || under(profile) {
		return true
	}
	home = strings.TrimSuffix(home, "/")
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
	home := strings.TrimSuffix(lease.Env.SandboxHome(), "/")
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
	if Withheld(cfg.Secrets(), at, home, lease.Backend.Home) {
		return "", &Unsent{Kind: UnsentKept}
	}
	// Resolve symlinks before checking restricted paths so links cannot bypass Withheld.
	real := lease.Env.FetchRealpath(ctx, at)
	if real == "" {
		return "", &Unsent{Kind: UnsentMissing}
	}
	if Withheld(cfg.Secrets(), real, home, lease.Backend.Home) {
		return "", &Unsent{Kind: UnsentKept}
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
	kept, err := mediacache.Keep(cfg, mediacache.Source{Name: path.Base(real)}, body, 0)
	if err != nil {
		return "", &Unsent{Kind: UnsentUnread, Reason: err.Error()}
	}
	return kept.Path, nil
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
		top, err := filepath.EvalSymlinks(b.Host)
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Join(top, filepath.FromSlash(strings.TrimPrefix(at, root))))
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
