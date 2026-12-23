package tree

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// buildSlots caps tree builds running at once across profiles and request shapes.
const buildSlots = 2

// oneshot is the source of single-answer shell sessions, which are not conversations the tree lists.
const oneshot = "oneshot"

// Trees shares identical tree builds between concurrent requests and keeps per-profile snapshots for session paging.
type Trees struct {
	mu     sync.Mutex
	builds map[string]*slot
	slots  chan struct{}
	// snapshots holds at most snapshotProfiles profile slots, least recently used first in order.
	snapshots map[string]*profileSlot
	order     []string
}

// New returns an empty tree host.
func New() *Trees {
	return &Trees{builds: map[string]*slot{}, slots: make(chan struct{}, buildSlots), snapshots: map[string]*profileSlot{}}
}

// Source names what a build reads: the profile, its session store, and the projects host.
type Source struct {
	Config   *config.Config
	Store    sessions.Store
	Projects *projects.Projects
}

// profileKey identifies the profile a snapshot belongs to.
func (s Source) profileKey() string {
	return fsx.Resolved(s.Config.ProfileDir(s.Config.Profile())) + "\x00" + s.Config.Profile()
}

// Ask shapes one build.
type Ask struct {
	// Previews carried per node, and whether lanes keep their session rows.
	Previews int
	Hydrate  bool
	// Window is the number of most recent sessions read, or zero for every session.
	Window int
	// Discovered adds repositories without loaded sessions as automatic projects.
	Discovered bool
	// Pinned adds pinned sessions beyond the window.
	Pinned bool
	// Only builds just the node with this ID.
	Only string
	// Collect records every node's ordered sessions for paging.
	Collect bool
}

// Built is a finished build with the profile's active project and whether the window cut the session list short.
type Built struct {
	Tree
	Active    string
	Truncated bool
	Collected map[string][]*sessionsv1.Session
}

// slot coordinates builds of one key: the build running now and the follow-up queued behind it.
type slot struct {
	queued, running *call
}

type call struct {
	done  chan struct{}
	built Built
	err   error
}

// Build runs one tree build, sharing it with identical requests that arrive before it starts reading. A request arriving while a
// build reads never gets that build, since it may predate a write the caller saw; it queues one follow-up build shared by every
// request arriving until that follow-up starts.
func (t *Trees) Build(ctx context.Context, src Source, ask Ask) (built Built, err error) {
	key := fmt.Sprintf("%s\x00%+v", src.profileKey(), ask)
	t.mu.Lock()
	s := t.builds[key]
	if s == nil {
		s = &slot{}
		t.builds[key] = s
	}
	c, ahead := s.queued, s.running
	leader := c == nil
	if leader {
		c = &call{done: make(chan struct{})}
		s.queued = c
	}
	t.mu.Unlock()
	if !leader {
		select {
		case <-c.done:
			return c.built, c.err
		case <-ctx.Done():
			return Built{}, ctx.Err()
		}
	}
	cancel := func() (Built, error) {
		c.err = ctx.Err()
		t.mu.Lock()
		if s.queued == c {
			s.queued = nil
		}
		if s.queued == nil && s.running == nil && t.builds[key] == s {
			delete(t.builds, key)
		}
		t.mu.Unlock()
		close(c.done)
		return Built{}, c.err
	}
	if ahead != nil {
		select {
		case <-ahead.done:
		case <-ctx.Done():
			return cancel()
		}
	}
	select {
	case t.slots <- struct{}{}:
	case <-ctx.Done():
		return cancel()
	}
	t.mu.Lock()
	s.queued, s.running = nil, c
	t.mu.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			c.err = fmt.Errorf("project tree build panic: %v", recovered)
			built, err = c.built, c.err
		}
		t.mu.Lock()
		if s.running == c {
			s.running = nil
		}
		if s.queued == nil && s.running == nil && t.builds[key] == s {
			delete(t.builds, key)
		}
		t.mu.Unlock()
		<-t.slots
		close(c.done)
	}()
	// Followers share this build, so it outlives the leader's cancellation.
	c.built, c.err = build(context.WithoutCancel(ctx), src, ask)
	return c.built, c.err
}

// local reports whether source labels a conversation the tree lists: local surfaces other than single answers. Messaging chats
// have their own section in clients, and scheduled, board, and machine sessions are not user conversations.
func local(source string) bool {
	return source == "" || authority.LocalSource(source) && source != oneshot
}

// listed reads the profile's session rows for the tree, newest first, and reports whether the window cut the list short.
func listed(ctx context.Context, src Source, window int, pinned bool) ([]*sessionsv1.Session, bool, error) {
	profile := src.Config.Profile()
	counts, err := src.Store.BySource(ctx, &sessionsv1.Filter{Profile: profile, MinMessages: proto.Int64(1)})
	if err != nil {
		return nil, false, err
	}
	var exclude []string
	for source := range counts {
		if !local(source) {
			exclude = append(exclude, source)
		}
	}
	slices.Sort(exclude)
	rows, more, err := src.Store.Bare(ctx, &sessionsv1.Filter{Profile: profile, Limit: int32(max(window, 0)), ExcludeSources: exclude,
		MinMessages: proto.Int64(1), KeepPins: pinned})
	return rows, window > 0 && more, err
}

// Resolver places folders in git by reading checkout metadata on disk, memoized for one build. A folder that no longer exists
// does not resolve, so a deleted worktree falls back to its recorded root or its path.
func Resolver() func(path string) (Checkout, bool) {
	type answer struct {
		found Checkout
		ok    bool
	}
	memo := map[string]answer{}
	return func(path string) (Checkout, bool) {
		if got, ok := memo[path]; ok {
			return got.found, got.ok
		}
		var got answer
		if path != "" && fsx.IsDir(path) {
			if top := worktrees.Checkout(path); top != "" {
				repo := worktrees.Main(top)
				got = answer{found: Checkout{Repo: repo, Tree: top, Main: fsx.Fold(repo) == fsx.Fold(top)}, ok: true}
			}
		}
		memo[path] = got
		return got.found, got.ok
	}
}

// memoized caches a path check for one build, since the tree asks per session rather than per path.
func memoized(check func(string) bool) func(string) bool {
	memo := map[string]bool{}
	return func(path string) bool {
		got, ok := memo[path]
		if !ok {
			got = check(path)
			memo[path] = got
		}
		return got
	}
}

// build gathers the inputs and runs the builder.
func build(ctx context.Context, src Source, ask Ask) (Built, error) {
	rows, truncated, err := listed(ctx, src, ask.Window, ask.Pinned)
	if err != nil {
		return Built{}, err
	}
	kept, err := src.Projects.List(false)
	if err != nil {
		return Built{}, err
	}
	resolve := Resolver()
	junk, plain := src.Projects.Junk()
	junk, plain = memoized(junk), memoized(plain)
	var found []projects.Found
	if ask.Discovered {
		policy := projects.Policy(src.Config)
		if _, err := projects.Reconcile(src.Config, policy); err != nil {
			return Built{}, err
		}
		if found, err = Repos(ctx, src, policy.Enabled, resolve, junk); err != nil {
			return Built{}, err
		}
	}
	in := Input{Projects: kept, Sessions: rows, Found: found, Resolve: resolve, Junk: junk, Plain: plain, Exists: memoized(fsx.IsDir),
		Previews: ask.Previews, Hydrate: ask.Hydrate, Only: ask.Only}
	if ask.Collect {
		in.Collect = map[string][]*sessionsv1.Session{}
	}
	out := Built{Tree: Build(in), Truncated: truncated, Collected: in.Collect}
	if active, ok := src.Projects.Active(src.Config); ok {
		out.Active = active.ID
	}
	return out, nil
}

// Repos merges repositories derived from session folders with the profile's scan cache (when cached is set), junk-filtered and
// ordered by latest session activity. Scan time is not session activity, so cached repositories never gain activity from it.
func Repos(ctx context.Context, src Source, cached bool, resolve func(string) (Checkout, bool), junk func(string) bool) ([]projects.Found,
	error) {
	byRoot := map[string]*projects.Found{}
	var order []string
	add := func(top string) *projects.Found {
		if got, ok := byRoot[top]; ok {
			return got
		}
		got := &projects.Found{Root: top}
		byRoot[top] = got
		order = append(order, top)
		return got
	}
	folders, err := src.Store.Folders(ctx, src.Config.Profile(), true)
	if err != nil {
		return nil, err
	}
	for _, folder := range folders {
		found, ok := resolve(folder.Path)
		if !ok || found.Repo == "" || junk(found.Repo) {
			continue
		}
		got := add(found.Repo)
		got.Sessions += folder.Sessions
		if folder.Last.After(got.Active) {
			got.Active = folder.Last
		}
	}
	if cached {
		scanned, err := projects.Discovered(src.Config)
		if err != nil {
			return nil, err
		}
		for _, repo := range scanned {
			if repo.Root == "" || junk(repo.Root) {
				continue
			}
			got := add(repo.Root)
			if repo.Label != "" {
				got.Label = repo.Label
			}
		}
	}
	out := make([]projects.Found, 0, len(order))
	for _, top := range order {
		got := *byRoot[top]
		got.Label = cmp.Or(got.Label, base(got.Root), got.Root)
		out = append(out, got)
	}
	slices.SortStableFunc(out, func(a, b projects.Found) int { return b.Active.Compare(a.Active) })
	return out, nil
}

// Fill records each session folder's resolved repository root on the profile's sessions that have none, so a session whose folder
// is later deleted still lands in its repository. It runs on explicit repository refreshes only, never on tree builds, and a
// session another process is writing is left for a later refresh.
func Fill(ctx context.Context, src Source, resolve func(string) (Checkout, bool)) {
	rows, _, err := src.Store.Bare(ctx, &sessionsv1.Filter{Profile: src.Config.Profile(), IncludeArchived: true, IncludeChildren: true,
		IncludeEmpty: true})
	if err != nil {
		log.Debug().Err(err).Msg("Failed to read sessions for repository root backfill")
		return
	}
	for _, row := range rows {
		if root(row) != "" || cwd(row) == "" {
			continue
		}
		found, ok := resolve(cwd(row))
		if !ok || found.Repo == "" {
			continue
		}
		repo := found.Repo
		if err := src.Store.Update(ctx, row.GetId(), sessions.Change{GitRoot: &repo}); err != nil {
			log.Debug().Err(err).Str("session", row.GetId()).Msg("Failed to record a session's repository root")
		}
	}
}
