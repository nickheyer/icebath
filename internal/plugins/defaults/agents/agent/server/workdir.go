package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Where a session's terminal backend runs.
const (
	placeLocal     = "local"
	placeContainer = "container"
	placeRemote    = "remote"
)

// workdirKey is the session record key that holds where the agent moved the session's working directory by itself.
const workdirKey = "_workdir"

// healClimb is the most folders climbed from a missing working directory to one that exists.
const healClimb = 64

// workdirRecord remembers the moves the agent made by itself, so a folder the user chose is told apart from one the agent settled in.
type workdirRecord struct {
	// Base is the directory the session had before the agent first moved it.
	Base string `json:"base,omitempty"`
	// Settled is the directory the agent last moved the session to.
	Settled string `json:"settled,omitempty"`
}

// workdirOf returns the session's record of moves the agent made, and whether it has one.
func workdirOf(session *sessionsv1.Session) (workdirRecord, bool) {
	var recorded struct {
		Workdir *workdirRecord `json:"_workdir"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil || recorded.Workdir == nil {
		return workdirRecord{}, false
	}
	return *recorded.Workdir, true
}

// placed returns the terminal backend of settings with where it runs, and whether this machine can check the session's folders: a
// container sees another file tree and a remote host is another machine. A profile without a usable backend counts as local.
func (a *Agent) placed(settings *config.Config) (backend terminal.Backend, place string, local bool) {
	if a.terminal == nil {
		return terminal.Backend{}, placeLocal, true
	}
	backend, err := a.terminal.Configured(settings)
	switch {
	case err != nil:
		return terminal.Backend{}, placeLocal, true
	case backend.Remote:
		return backend, placeRemote, false
	case backend.Container:
		return backend, placeContainer, false
	}
	return backend, placeLocal, true
}

// Workdir reports the working directory of r's session as its terminal backend sees it. With heal it repairs a directory that no
// longer exists, and with follow it moves the session to the worktree its shell settled in. Both only act on a local backend:
// a container path and a remote path are not folders this machine can look at.
func (a *Agent) Workdir(ctx context.Context, r *run, heal, follow bool) (*agentv1.WorkdirResponse, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	id := r.sessionID()
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	settings := a.settings(r)
	out := &agentv1.WorkdirResponse{}
	if heal {
		if from, to := a.healDir(ctx, r); to != "" {
			out.Moved, out.Previous = true, from
			out.Said = "The session's folder " + fsx.Tilde(from) + " no longer exists, so the session moved to " + fsx.Tilde(to) + "."
		}
	}
	if follow && !out.Moved {
		if from, to := a.followShell(ctx, r); to != "" {
			out.Moved, out.Previous = true, from
			out.Said = "The session moved to " + fsx.Tilde(to) + ", the worktree its commands settled in."
		}
	}
	if out.Moved {
		if session, err = store.Get(ctx, id); err != nil {
			return nil, err
		}
	}
	dir := session.GetDirectory()
	backend, place, local := a.placed(settings)
	out.Directory, out.Backend, out.Place, out.Exists = dir, backend.Name, place, true
	if a.terminal != nil {
		out.ShellDirectory = a.terminal.Folder(settings, id)
	}
	switch {
	case local:
		out.TerminalDirectory, out.Exists = dir, dir == "" || fsx.IsDir(dir)
	case place == placeContainer:
		// A container runs in the session's folder only where that folder is mounted into it.
		out.Exists = dir == "" || fsx.IsDir(dir)
		if backend.Mount != nil && dir != "" {
			host, sandbox := backend.Mount(settings, dir)
			out.TerminalDirectory = terminal.TranslateMounted(dir, host, sandbox)
		}
	}
	// A backend already running for the session knows exactly where its commands start.
	if a.terminal != nil && !local {
		if lease := a.terminal.Held(settings, id, dir); lease != nil {
			out.TerminalDirectory = cmp.Or(lease.Folder(dir), out.TerminalDirectory)
			lease.Release()
		}
	}
	if out.Said == "" {
		switch {
		case dir == "":
			out.Said = "This session has no working folder."
		case !out.Exists:
			out.Said = "The session's folder " + fsx.Tilde(dir) + " no longer exists. Ask for a repair, or move the session with /cd."
		case place == placeRemote:
			out.Said = "Commands run on " + cmp.Or(backend.Title, backend.Name) + ", a remote machine this one cannot look into."
		case place == placeContainer && out.TerminalDirectory == "":
			out.Said = "Commands run in " + cmp.Or(backend.Title, backend.Name) + ", which does not mount " + fsx.Tilde(dir) + "."
		default:
			out.Said = "Commands run in " + fsx.Tilde(cmp.Or(out.TerminalDirectory, dir)) + "."
		}
	}
	return out, nil
}

// movable reports whether the agent may move the working directory of r's session by itself: a top-level session it runs here.
// A subagent works in the folder its parent gave it, and a one-shot run never outlives its folder.
func (a *Agent) movable(r *run) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.child == nil && !r.delegated && !r.oneshot && !r.reading
}

// healDir repairs the working directory of r's session when it no longer exists on a local backend, as after a worktree was
// removed: the session moves to the repository root of the nearest folder that still exists, or to that folder outside a
// repository. A nearest folder that is no place to work, such as the root of the file system, is never used: the session moves to
// the folder its profile starts new sessions in instead. It returns the directory left and the one moved to, both empty when nothing
// moved.
func (a *Agent) healDir(ctx context.Context, r *run) (from, to string) {
	if !a.movable(r) {
		return "", ""
	}
	store, err := a.store()
	if err != nil {
		return "", ""
	}
	id := r.sessionID()
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", ""
	}
	dir := session.GetDirectory()
	if dir == "" || !filepath.IsAbs(dir) || fsx.IsDir(dir) {
		return "", ""
	}
	settings := a.settings(r)
	if _, _, local := a.placed(settings); !local {
		return "", ""
	}
	healed := healedDir(ctx, dir)
	if healed == "" || bareFolder(healed) {
		// The nearest folder that still exists is no place to work, such as the root of the file system, so the session moves to the
		// folder a new session of its profile starts in, and to the home folder when that is gone too.
		folder, err := a.sessions.Folder(settings)
		if err != nil || !fsx.IsDir(folder) || bareFolder(folder) {
			folder, err = os.UserHomeDir()
		}
		if err != nil || !fsx.IsDir(folder) {
			return "", ""
		}
		healed = folder
	}
	if healed == dir {
		return "", ""
	}
	if !a.moveTo(ctx, r, session, healed, workdirRecord{}) {
		return "", ""
	}
	a.tell(r, "This session's folder "+fsx.Tilde(dir)+" no longer exists, so the session moved to "+fsx.Tilde(healed)+".")
	return dir, healed
}

// healedDir returns the folder that stands in for the missing folder dir: the main checkout of the repository that holds its
// nearest existing ancestor, or that ancestor outside a repository. It returns "" when no ancestor exists.
func healedDir(ctx context.Context, dir string) string {
	probe := dir
	for range healClimb {
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		if probe = parent; fsx.IsDir(probe) {
			break
		}
	}
	if !fsx.IsDir(probe) {
		return ""
	}
	// A removed worktree leaves its repository behind: the shared git folder names the main checkout.
	if common := git.CommonDir(ctx, probe, nil); common != "" && filepath.Base(common) == ".git" && fsx.IsDir(filepath.Dir(common)) {
		return filepath.Dir(common)
	}
	return cmp.Or(git.Root(ctx, probe, nil), probe)
}

// bareFolder reports whether path is a folder no session works in: the root of a file system, or the folder home folders live in.
func bareFolder(path string) bool {
	path = filepath.Clean(path)
	if filepath.Dir(path) == path {
		return true
	}
	home, err := os.UserHomeDir()
	return err == nil && path == filepath.Dir(filepath.Clean(home))
}

// followShell moves r's session to the folder its shell settled in when that is another worktree of the repository the session is
// in, as after the agent made a worktree and worked there. A plain change of folder is browsing and moves nothing, and a folder
// the user moved the session to is never left: one moved between replies of this run (lookedAt), and one moved after the agent's
// last move, which the session record remembers across restarts. It returns the directory left and the one moved to, both empty when nothing moved.
func (a *Agent) followShell(ctx context.Context, r *run) (from, to string) {
	if a.terminal == nil || !a.movable(r) {
		return "", ""
	}
	store, err := a.store()
	if err != nil {
		return "", ""
	}
	id := r.sessionID()
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", ""
	}
	settings := a.settings(r)
	if _, _, local := a.placed(settings); !local {
		return "", ""
	}
	dir, shell := session.GetDirectory(), a.terminal.Folder(settings, id)
	// A folder the user moved the session to between replies is kept (lookedAt), and a change made during the reply is the agent's own.
	r.mu.Lock()
	pinned := r.dirPinned
	if !pinned {
		r.dirSeen = dir
	}
	r.mu.Unlock()
	if pinned || dir == "" || shell == "" || !filepath.IsAbs(shell) {
		return "", ""
	}
	dir, shell = filepath.Clean(dir), filepath.Clean(shell)
	if shell == dir || !fsx.IsDir(shell) || !fsx.IsDir(dir) {
		return "", ""
	}
	// The session left the folder it started in or the one the agent last moved it to only by the user's hand.
	record, recorded := workdirOf(session)
	if recorded && dir != filepath.Clean(record.Base) && dir != filepath.Clean(record.Settled) {
		return "", ""
	}
	landed, current := git.Root(ctx, shell, nil), git.Root(ctx, dir, nil)
	if landed == "" || current == "" || landed == current {
		return "", ""
	}
	if shared := git.CommonDir(ctx, shell, nil); shared == "" || shared != git.CommonDir(ctx, dir, nil) {
		return "", ""
	}
	if !a.moveTo(ctx, r, session, shell, workdirRecord{Base: cmp.Or(record.Base, dir), Settled: shell}) {
		return "", ""
	}
	a.tell(r, "This session moved to "+fsx.Tilde(shell)+", the worktree its commands settled in.")
	return dir, shell
}

// moveTo moves the session to folder the way a move asked for by the user does, so its git branch, terminal and move hooks follow,
// and stores record when it names a move. It reports whether the session moved.
func (a *Agent) moveTo(ctx context.Context, r *run, session *sessionsv1.Session, folder string, record workdirRecord) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	id, profile := session.GetId(), a.config.In(session.GetProfile())
	if a.projects != nil {
		if _, err := a.projects.Move(ctx, profile, id, folder, false); err != nil {
			log.Debug().Str("session", id).Str("folder", folder).Err(err).Msg("Could not move the session's working directory")
			return false
		}
	} else {
		generation, err := store.SetDirectory(ctx, id, folder, "", "", true)
		if err != nil || generation == 0 {
			log.Debug().Str("session", id).Str("folder", folder).Err(err).Msg("Could not move the session's working directory")
			return false
		}
		if a.terminal != nil {
			a.terminal.Follow(profile, id, folder)
		}
	}
	if record != (workdirRecord{}) {
		_, err := store.UpdateAtTip(context.WithoutCancel(ctx), id, workdirKey, func(json.RawMessage) (any, error) { return record, nil })
		if err != nil && !errors.Is(err, sessions.ErrNotFound) {
			log.Debug().Str("session", id).Err(err).Msg("Could not record the session's working directory move")
		}
	}
	// The agent made this move, so it never reads as the user's.
	r.mu.Lock()
	r.dirSeen = folder
	r.mu.Unlock()
	a.changed(r)
	return true
}

// lookedAt notes the folder of r's session as a reply starts. A folder other than the one the agent last saw was moved there by the
// user between replies, as with /cd or a move into a project, so from then on the session keeps it and never follows its shell
// into another worktree.
func (a *Agent) lookedAt(ctx context.Context, r *run) {
	if !a.movable(r) {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return
	}
	dir := session.GetDirectory()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dirSeen != "" && dir != "" && filepath.Clean(dir) != filepath.Clean(r.dirSeen) {
		r.dirPinned = true
	}
	r.dirSeen = dir
}

// settled follows the shell of r's session once a reply ended, off the reply's own path.
func (a *Agent) settled(r *run) {
	if a.terminal == nil || !a.movable(r) {
		return
	}
	a.aside(func() { a.followShell(a.ctx, r) })
}
