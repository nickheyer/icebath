package terminal

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// System and user credential paths excluded from host delivery.
var (
	KeptFolders = []string{"/etc", "/proc", "/sys", "/dev", "/root", "/boot", "/var/log", "/var/lib", "/var/run"}
	KeyFolders  = []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".config", ".azure", ".gcloud", "Library/Keychains", ".netrc",
		".pgpass", ".npmrc", ".pypirc", ".git-credentials"}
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

// Withheld reports whether p is inside a restricted system, credential, or profile directory.
func Withheld(p, home, profile string) bool {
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
		for _, kept := range KeyFolders {
			if under(path.Join(home, kept)) {
				return true
			}
		}
		return false
	}
	// When sandbox home is unknown, reject matching credential directory segments anywhere in the path.
	padded := p + "/"
	for _, kept := range KeyFolders {
		if strings.Contains(padded, "/"+kept+"/") {
			return true
		}
	}
	return false
}

// Leased lazily acquires the session's active sandbox lease on the first held call and returns a release function.
// Returns nil if there is no session, no sandbox, or folder returns an error.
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
		lease = t.Held(cfg, session, dir)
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
	if lease == nil {
		return "", &Unsent{Kind: UnsentStopped}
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
	if Withheld(at, home, lease.Backend.Home) {
		return "", &Unsent{Kind: UnsentKept}
	}
	// Resolve symlinks before checking restricted paths so links cannot bypass Withheld.
	real := lease.Env.FetchRealpath(ctx, at)
	if real == "" {
		return "", &Unsent{Kind: UnsentMissing}
	}
	if Withheld(real, home, lease.Backend.Home) {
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
