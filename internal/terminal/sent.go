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

// Folders of a sandbox, and of this computer, no file is sent to a person from: where a system keeps what is its own, and the folders and
// files of a home that hold keys and passwords, by their place in the home
var (
	KeptFolders = []string{"/etc", "/proc", "/sys", "/dev", "/root", "/boot", "/var/log", "/var/lib", "/var/run"}
	KeyFolders  = []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".config", ".azure", ".gcloud", "Library/Keychains", ".netrc",
		".pgpass", ".npmrc", ".pypirc", ".git-credentials"}
)

// Why a file a reply names in a sandbox is not had on this computer, which whoever sends it on words for who reads it
const (
	// The path is neither whole nor from the home of the sandbox
	UnsentPartial = "partial"
	// There is no such file
	UnsentMissing = "missing"
	// No sandbox runs for the session the reply was written in, or the reply has none
	UnsentStopped = "stopped"
	// Strict sending is on, so nothing is read out of a sandbox
	UnsentStrict = "strict"
	// It is in a folder no file is sent from, or a link leads there
	UnsentKept = "kept"
	// It could not be read out of the sandbox
	UnsentUnread = "unread"
)

// A file a reply names in a sandbox that is not had on this computer
type Unsent struct {
	// Why, one of the kinds above
	Kind string
	// What the backend or the file system said of a file that could not be read out, empty when it said nothing
	Reason string
}

// Whether a path of a sandbox is one no file is sent to a person from. Home is the home of the sandbox's user, where that is known, and
// profile is where the sandbox sees the profile's folder, which holds the credential files it was handed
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
	// A home nobody knows may be any folder, so the folders of a home are refused wherever they turn up
	padded := p + "/"
	for _, kept := range KeyFolders {
		if strings.Contains(padded, "/"+kept+"/") {
			return true
		}
	}
	return false
}

// Leased leases the session's current command sandbox, if any, for the files that a single reply from the session mentions. The first
// held call takes the lease and later calls return the same lease. held returns nil when the session has no sandbox or there is no
// session, and release releases the lease. folder returns the session's working folder, read at the first held call, and an error from
// folder, such as for a missing session, means there is no sandbox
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

// The file of this computer that holds what a path the commands of the profile named stands for, where they run in a sandbox: a file of
// the profile's caches where it is kept here, one of the folder the sandbox shares with this computer by its place in that folder, and any
// other read out of the sandbox the reply's session runs in, which sandbox gives as Leased does, into the media cache, limit bytes of it
// at most. Never one of the folders Withheld keeps back nor one a link leads into, and nothing read out of a sandbox with strict on;
// else why it is not had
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
	// A file of the folder the sandbox shares with this computer is here already
	if shared, mount := lease.Env.Mount(); shared != "" {
		if host := Unmounted(at, shared, mount); host != "" && fsx.IsFile(host) {
			return host, nil
		}
	}
	// A sandbox is none of the folders strict sending sends from
	if strict {
		return "", &Unsent{Kind: UnsentStrict}
	}
	if Withheld(at, home, lease.Backend.Home) {
		return "", &Unsent{Kind: UnsentKept}
	}
	// Where the path leads decides, so a link into a folder nothing is sent from is refused as the folder is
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
