package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

const (
	// Finished subagents whose goal and delegation stay known, for what their processes are attributed to
	recentSubagents = 200
	// Hops a walk up the spawn tree takes before it gives up
	treeHops = 8
	// Newest bytes of a transcript a tail reads
	tailBytes = 16 << 10
	// Name of the index of the spawn trees kept for a session
	treesIndex = "_index.jsonl"
	// Layout of the second a kept spawn tree finished at, which names its file
	treeStamp = "20060102T150405"
)

// Subagents running in this process, in the order they were spawned, and what is kept of those that finished
type spawnTree struct {
	mu   sync.Mutex
	live []*child
	// Goal and delegation of finished subagents, by id, the oldest dropped past the cap
	recent map[string]finished
	order  []string
	// Spawn trees whose new subagents are refused, by the run of the session at the top of each
	paused map[*run]bool
	// Short numbers of the delegations of each session, such as set 2, by delegation id
	sets map[string]map[string]int
	// The cost of many parallel subagents was warned of
	warned bool
}

type finished struct {
	goal, delegation, owner string
}

func newSpawnTree() *spawnTree {
	return &spawnTree{recent: map[string]finished{}, sets: map[string]map[string]int{}, paused: map[*run]bool{}}
}

func (t *spawnTree) add(c *child) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live = append(t.live, c)
}

// Takes the finished subagent off the live list, keeping its goal and delegation
func (t *spawnTree) remove(c *child) {
	t.mu.Lock()
	defer t.mu.Unlock()
	i := slices.Index(t.live, c)
	if i < 0 {
		return
	}
	t.live = slices.Delete(t.live, i, i+1)
	t.recent[c.id] = finished{goal: c.goal, delegation: c.delegation, owner: c.owner}
	t.order = append(t.order, c.id)
	for len(t.order) > recentSubagents {
		delete(t.recent, t.order[0])
		t.order = t.order[1:]
	}
}

// Live subagent of the id, nil when none runs
func (t *spawnTree) find(id string) *child {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.live {
		if c.id == id {
			return c
		}
	}
	return nil
}

// Live subagent whose session is the one given, nil when none
func (t *spawnTree) bySession(session string) *child {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.live {
		if c.session() == session {
			return c
		}
	}
	return nil
}

func (t *spawnTree) snapshot() []*child {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.live)
}

// Refuses or lets through new subagents of the spawn tree the session's run is in, every other tree going on as it did
func (t *spawnTree) setPaused(r *run, paused bool) bool {
	top := r.root()
	t.mu.Lock()
	defer t.mu.Unlock()
	if paused {
		t.paused[top] = true
	} else {
		delete(t.paused, top)
	}
	return paused
}

// Whether new subagents of the spawn tree the run is in are refused
func (t *spawnTree) isPaused(r *run) bool {
	top := r.root()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.paused[top]
}

// Run of the session at the top of the spawn tree the run is in, the run itself for a session of its own
func (r *run) root() *run {
	if c := r.subagent(); c != nil {
		return c.root()
	}
	return r
}

// Forgets the pause of a spawn tree whose session the agent let go
func (t *spawnTree) unpause(top *run) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.paused, top)
}

// Short tag of a delegation within its session, such as set 2, numbered in the order the session's delegations came
func (t *spawnTree) tag(session, delegation string) string {
	if delegation == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sets := t.sets[session]
	if sets == nil {
		sets = map[string]int{}
		t.sets[session] = sets
	}
	n, ok := sets[delegation]
	if !ok {
		n = len(sets) + 1
		sets[delegation] = n
	}
	return fmt.Sprintf("set %d", n)
}

// Whether the subagent belongs to the spawn tree of the session: started by it or below one it started, or by a session its compression
// chain holds. The sessions that started it and those above it are walked first, so the chain is read only when none of them is the
// session
func (a *Agent) owns(c *child, session string, lineage func() []string) bool {
	var owners []string
	owner := c.owner
	for range treeHops {
		if owner == session {
			return true
		}
		owners = append(owners, owner)
		parent := a.tree.bySession(owner)
		if parent == nil {
			break
		}
		owner = parent.owner
	}
	chain := lineage()
	return slices.ContainsFunc(owners, func(held string) bool { return slices.Contains(chain, held) })
}

// Sessions of the compression chain the session is in, for subagents started before it continued in a new session
func (a *Agent) lineage(ctx context.Context, session string) []string {
	store, err := a.store()
	if err != nil {
		return nil
	}
	chain, err := store.Lineage(ctx, session)
	if err != nil {
		return nil
	}
	return chain
}

// The compression chain of the session, read from the store the first time it is asked for and given again after that, for the one call
// it is made for
func (a *Agent) ancestry(ctx context.Context, session string) func() []string {
	return sync.OnceValue(func() []string { return a.lineage(ctx, session) })
}

// Live subagents of the session's spawn tree, in spawn order
func (a *Agent) owned(ctx context.Context, session string) []*child {
	return a.ownedBy(session, a.ancestry(ctx, session))
}

// Live subagents of the session's spawn tree, in spawn order, its compression chain read as the call reads it
func (a *Agent) ownedBy(session string, lineage func() []string) []*child {
	var out []*child
	for _, c := range a.tree.snapshot() {
		if a.owns(c, session, lineage) {
			out = append(out, c)
		}
	}
	return out
}

// A live subagent as the spawn tree lists it
func (c *child) listed() *agentv1.LiveSubagent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &agentv1.LiveSubagent{Id: c.id, ParentId: c.parentID, Depth: int32(c.depth - 1), Goal: c.goal, DelegationId: c.delegation, Model: c.model,
		Started: timestamppb.New(c.started), Status: c.status, ToolCount: int32(c.tools), LastTool: c.tool, Steering: c.steering,
		Transcript: c.transcript.path, SessionId: c.session(), TaskIndex: int32(c.index), TaskCount: int32(c.count)}
}

// Live subagents of the session's spawn tree with the pause, the limits and the session's failed background delegations; a look that never
// takes the session
func (a *Agent) Subagents(ctx context.Context, session string) (*agentv1.SubagentsResponse, error) {
	r := a.here(session)
	if r == nil {
		store, err := a.store()
		if err != nil {
			return nil, err
		}
		record, err := store.Get(ctx, session)
		if err != nil {
			return nil, err
		}
		r = a.detached(record)
	}
	return a.subagentsOf(ctx, r, session), nil
}

// Live subagents of the spawn tree of the session the run holds, with the pause, the limits and its failed background delegations, its
// compression chain read once for all of them and only when one of them needs it
func (a *Agent) subagentsOf(ctx context.Context, r *run, session string) *agentv1.SubagentsResponse {
	settings := a.settings(r)
	out := &agentv1.SubagentsResponse{Paused: a.tree.isPaused(r), MaxSpawnDepth: int32(maxSpawnDepth(settings)),
		MaxConcurrentChildren: int32(maxChildren(settings))}
	lineage := a.ancestry(ctx, session)
	for _, c := range a.ownedBy(session, lineage) {
		out.Subagents = append(out.Subagents, c.listed())
	}
	out.Failed = a.async.failed(settings, session, lineage)
	return out
}

// Stops one subagent of the session's spawn tree; whether it still ran
func (a *Agent) Interrupt(ctx context.Context, session, id string) bool {
	c := a.tree.find(id)
	if c == nil || !a.owns(c, session, a.ancestry(ctx, session)) {
		return false
	}
	return c.interrupt("You stopped subagent “" + c.named() + "” in the app.")
}

// Sends the person's guidance to the reply running: read at the next step of the session's agent and every subagent running under it, or of
// one subagent of its spawn tree; why it was not taken when it was not
func (a *Agent) Steer(ctx context.Context, session, id, text string) (bool, string) {
	if text = strings.TrimSpace(text); text == "" {
		return false, "Type a message to send to the agent first."
	}
	r, err := a.run(session)
	if err != nil {
		return false, tui.Reason(err)
	}
	if id == "" {
		if !a.steerAll(ctx, r, text, false, "") {
			return false, "No reply is running, so there is nothing to steer. Send the text as a message instead."
		}
		return true, ""
	}
	c := a.tree.find(id)
	if c == nil || !a.owns(c, session, a.ancestry(ctx, session)) {
		return false, "That subagent is no longer running in this session."
	}
	return a.steerOne(r, c, text)
}

// Newest part of the transcript of a subagent the session's spawn tree runs or ran, false when it left none
func (a *Agent) Tail(ctx context.Context, session, id string) (string, bool, bool, error) {
	path := ""
	lineage := a.ancestry(ctx, session)
	if c := a.tree.find(id); c != nil && a.owns(c, session, lineage) {
		path = c.transcript.path
	}
	if path == "" {
		var err error
		if path, err = a.transcriptOf(ctx, session, id, lineage); err != nil {
			return "", false, false, err
		}
	}
	if path == "" {
		return "", false, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, false, nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, false, nil
	}
	start := max(info.Size()-tailBytes, 0)
	data := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(data, start); err != nil && len(data) == 0 {
		return "", false, false, nil
	}
	text := strings.ToValidUTF8(string(data), "�")
	if start > 0 {
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = rest
		}
	}
	return text, true, start > 0, nil
}

// Transcript a finished subagent of the session's conversation kept, found through the sessions it delegated to, hop by hop down from the
// session and its compression chain: each hop reads the stored subagents of the sessions it starts from, as delegatedFrom gives them
func (a *Agent) transcriptOf(ctx context.Context, session, id string, lineage func() []string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	children := a.delegatedFrom(ctx, store)
	owners := append([]string{session}, lineage()...)
	for range treeHops {
		delegated, err := children(owners)
		if err != nil {
			return "", err
		}
		var next []string
		for _, owner := range owners {
			for _, k := range delegated[owner] {
				if k.id == id {
					return k.transcript, nil
				}
				next = append(next, k.session)
			}
		}
		if len(next) == 0 {
			break
		}
		owners = next
	}
	return "", nil
}

// Folder the spawn trees of a session are kept in
func (a *Agent) treesDir(profile, session string) string {
	return filepath.Join(a.config.ProfileDir(profile), "spawn-trees", cmp.Or(safeName(session), "default"))
}

// File name part of a session id, nothing a path could climb out by
func safeName(name string) string {
	return strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(name)
}

// Keeps a finished spawn tree of the session, a tree kept again under its time keeping its one index entry
func (a *Agent) SaveTree(session string, tree *agentv1.SpawnTree) (string, error) {
	r, err := a.run(session)
	if err != nil {
		return "", err
	}
	return a.saveTree(r, session, tree)
}

// Keeps a finished spawn tree of the session the run is of, in the folder of its profile
func (a *Agent) saveTree(r *run, session string, tree *agentv1.SpawnTree) (string, error) {
	if len(tree.GetSubagents()) == 0 {
		return "", connect.NewError(connect.CodeInvalidArgument, "There were no subagents, so nothing was saved.")
	}
	if tree.Finished == nil {
		tree.Finished = timestamppb.Now()
	}
	tree.SessionId = session
	dir := a.treesDir(r.profileName(), session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, tree.GetFinished().AsTime().UTC().Format(treeStamp)+".json")
	tree.Path = path
	_, statErr := os.Stat(path)
	data, err := protojson.Marshal(tree)
	if err != nil {
		return "", err
	}
	if err := fsx.Write(path, data, 0o600); err != nil {
		return "", errors.New("The subagent tree could not be saved. " + strs.Full(err.Error()))
	}
	if statErr == nil {
		return path, nil
	}
	entry := &agentv1.SpawnTree{SessionId: session, Started: tree.Started, Finished: tree.Finished, Label: tree.Label, Path: path}
	line, err := protojson.Marshal(entry)
	if err != nil {
		return path, nil
	}
	index, err := os.OpenFile(filepath.Join(dir, treesIndex), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return path, nil
	}
	defer index.Close()
	index.Write(append(line, '\n'))
	return path, nil
}

// Spawn trees kept for the session, or every session of its profile, newest first, with the subagents each holds; a look that never takes
// the session
func (a *Agent) Trees(session string, every bool, limit int) ([]*agentv1.SpawnTree, []int32, error) {
	r := a.here(session)
	if r == nil {
		store, err := a.store()
		if err != nil {
			return nil, nil, err
		}
		record, err := store.Get(a.ctx, session)
		if err != nil {
			return nil, nil, err
		}
		r = a.detached(record)
	}
	trees, counts := a.treesOf(r, session, every, limit)
	return trees, counts, nil
}

// A file of a kept spawn tree as a listing of them finds it: its path, what a look at it said, the second its name says the tree finished
// at, and what it lists as once it is read
type treeFile struct {
	path string
	// Version of the file and whether it is settled (fsx.Settled), from one look before it is read
	version string
	settled bool
	stamp   time.Time
	name    string
	named   bool
	listing *treeListing
}

// Spawn trees kept for the session the run holds, or every session of its profile, newest first, with the subagents each holds. A file
// is read only when what it lists as is not kept from an earlier read of it as it is now, and only when it may be among those the list
// holds: SaveTree names each file for the second its tree finished at, so the files are taken newest name first, and once as many trees
// are known as the list holds, a file named for a second that ends before the oldest of them can hold none of them. A tree read whose
// name is not the second it finished at leaves the names nothing to go by, and every file is read then
func (a *Agent) treesOf(r *run, session string, every bool, limit int) ([]*agentv1.SpawnTree, []int32) {
	root := filepath.Join(a.config.ProfileDir(r.profile), "spawn-trees")
	dirs := []string{a.treesDir(r.profile, session)}
	if every {
		dirs = nil
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(root, e.Name()))
			}
		}
	}
	if limit <= 0 {
		limit = 50
	}
	call := a.listings.begin()
	defer a.listings.end(call)
	// Every file in the order the folders and their names give, which orders the trees that finished at the same time
	var files []*treeFile
	for _, dir := range dirs {
		paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		for _, path := range paths {
			version, settled := fsx.Settled(path)
			if version == "" {
				continue
			}
			file := &treeFile{path: path, version: version, settled: settled}
			file.stamp, file.name, file.named = stampOf(path)
			if file.listing = a.listings.kept(call, path, version, settled); file.listing == nil && !file.named {
				file.listing = a.listings.read(call, path, version, settled)
			}
			files = append(files, file)
		}
	}
	// The newest times the trees known finished at, as many as the list holds, newest first
	var newest []time.Time
	known := func(tree *agentv1.SpawnTree) {
		finished := tree.GetFinished().AsTime()
		at, _ := slices.BinarySearchFunc(newest, finished, func(kept, target time.Time) int { return target.Compare(kept) })
		if newest = slices.Insert(newest, at, finished); len(newest) > limit {
			newest = newest[:limit]
		}
	}
	misnamed := false
	// Whether the tree read from a file named for a second finished in another
	wrong := func(file *treeFile) bool {
		return file.named && file.listing.tree.GetFinished().AsTime().UTC().Format(treeStamp) != file.name
	}
	var unread []*treeFile
	for _, file := range files {
		switch {
		case file.listing == nil:
			unread = append(unread, file)
		case file.listing.tree != nil:
			known(file.listing.tree)
			misnamed = misnamed || wrong(file)
		}
	}
	slices.SortStableFunc(unread, func(x, y *treeFile) int { return y.stamp.Compare(x.stamp) })
	for _, file := range unread {
		if !misnamed && len(newest) >= limit && !file.stamp.Add(time.Second).After(newest[limit-1]) {
			break
		}
		file.listing = a.listings.read(call, file.path, file.version, file.settled)
		if file.listing.tree != nil {
			known(file.listing.tree)
			misnamed = misnamed || wrong(file)
		}
	}
	var found []*treeListing
	for _, file := range files {
		if file.listing != nil && file.listing.tree != nil {
			found = append(found, file.listing)
		}
	}
	slices.SortStableFunc(found, func(x, y *treeListing) int {
		return y.tree.GetFinished().AsTime().Compare(x.tree.GetFinished().AsTime())
	})
	found = found[:min(limit, len(found))]
	trees, counts := make([]*agentv1.SpawnTree, len(found)), make([]int32, len(found))
	for i, k := range found {
		trees[i], counts[i] = proto.Clone(k.tree).(*agentv1.SpawnTree), k.count
	}
	return trees, counts
}

// The second a kept tree's file name says it finished at and the name that says it, false for a name that says none
func stampOf(path string) (time.Time, string, bool) {
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	at, err := time.Parse(treeStamp, name)
	if err != nil || at.Format(treeStamp) != name {
		return time.Time{}, "", false
	}
	return at, name, true
}

// Files of kept spawn trees whose listings stay kept past a call that did not look at them
const treeListingsKept = 1024

// A kept spawn tree as the list of them shows it, read from its file, with the size and time the file had when it was read
type treeListing struct {
	version string
	// The tree without its subagents, and how many it holds; nil for a file that holds no tree that could be read
	tree  *agentv1.SpawnTree
	count int32
	// Call that last looked at it
	seen uint64
}

// Listings of the kept spawn trees read so far, by file, which a file keeps while its version stays what it was when it was read, kept only
// from a settled file
type treeListings struct {
	mu    sync.Mutex
	files map[string]*treeListing
	calls uint64
}

// Number of a call that lists kept trees
func (l *treeListings) begin() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.calls
}

// What the file lists as, kept from when it was read with the version the look at it finds now; nil when it was not read so or changed a
// moment ago
func (l *treeListings) kept(call uint64, path, version string, settled bool) *treeListing {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.files[path]
	if k == nil || !settled || k.version != version {
		return nil
	}
	k.seen = call
	return k
}

// Reads what the file lists as, kept under the version the look at it found when the file is settled
func (l *treeListings) read(call uint64, path, version string, settled bool) *treeListing {
	k := &treeListing{version: version, seen: call}
	if tree, err := readTree(path); err == nil {
		k.count = int32(len(tree.GetSubagents()))
		tree.Subagents, tree.Path = nil, path
		k.tree = tree
	}
	if !settled {
		return k
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.files == nil {
		l.files = map[string]*treeListing{}
	}
	l.files[path] = k
	return k
}

// Lets go, once more files are kept than the cap, of those the call did not look at
func (l *treeListings) end(call uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.files) <= treeListingsKept {
		return
	}
	for path, k := range l.files {
		if k.seen != call {
			delete(l.files, path)
		}
	}
}

func readTree(path string) (*agentv1.SpawnTree, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	tree := &agentv1.SpawnTree{}
	if err := protojson.Unmarshal(data, tree); err != nil {
		return nil, err
	}
	return tree, nil
}

// A kept spawn tree of the profile, refused when the path lies outside the profile's spawn trees
func (a *Agent) LoadTree(profile, path string) (*agentv1.SpawnTree, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "The saved subagent tree could not be opened. "+strs.Full(err.Error()))
	}
	trees, err := filepath.EvalSymlinks(filepath.Join(a.config.ProfileDir(profile), "spawn-trees"))
	if err != nil || !fsx.Within(resolved, trees) {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("%s is not among the saved subagent trees of %s, so it can't be opened.", resolved,
			profile))
	}
	tree, err := readTree(resolved)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The saved subagent tree could not be read. "+strs.Full(err.Error()))
	}
	tree.Path = resolved
	return tree, nil
}

// Depth of the spawn tree the settings allow, never below one
func maxSpawnDepth(settings *config.Config) int {
	n := settings.GetInt(delegationconfig.MaxSpawnDepth)
	if n < 1 {
		log.Warn().Msgf("subagent depth %d is below the floor 1; using 1", n)
		return 1
	}
	return n
}

// Subagents of one call, and background delegations at once, the settings allow, which hold one at least
func maxChildren(settings *config.Config) int {
	return settings.GetInt(delegationconfig.MaxConcurrent)
}

func (s *service) Subagents(ctx context.Context, request *agentv1.SubagentsRequest) (*agentv1.SubagentsResponse, error) {
	r, err := s.agent.look(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.agent.subagentsOf(ctx, r, request.GetSessionId()), nil
}

// Stops one subagent of the session: only the process that runs the session runs its subagents
func (s *service) Interrupt(ctx context.Context, request *agentv1.InterruptRequest) (*agentv1.InterruptResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if s.agent.here(request.GetSessionId()) == nil {
		if err := s.agent.elsewhere(request.GetSessionId()); err != nil {
			return nil, err
		}
		return &agentv1.InterruptResponse{}, nil
	}
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	return &agentv1.InterruptResponse{Found: s.agent.Interrupt(ctx, request.GetSessionId(), request.GetSubagentId())}, nil
}

// Sends guidance to the reply running in the session: refused where another process runs it, as only that process runs its reply
func (s *service) Steer(ctx context.Context, request *agentv1.SteerRequest) (*agentv1.SteerResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if s.agent.here(request.GetSessionId()) == nil {
		if err := s.agent.elsewhere(request.GetSessionId()); err != nil {
			return nil, err
		}
		return &agentv1.SteerResponse{Reason: "No reply is running, so there is nothing to steer. Send the text as a message instead."}, nil
	}
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	queued, reason := s.agent.Steer(ctx, request.GetSessionId(), request.GetSubagentId(), request.GetText())
	return &agentv1.SteerResponse{Queued: queued, Reason: reason}, nil
}

func (s *service) Pause(ctx context.Context, request *agentv1.PauseRequest) (*agentv1.PauseResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &agentv1.PauseResponse{Paused: s.agent.tree.setPaused(r, request.GetPaused())}, nil
}

func (s *service) Tail(ctx context.Context, request *agentv1.TailRequest) (*agentv1.TailResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	text, ok, truncated, err := s.agent.Tail(ctx, request.GetSessionId(), request.GetSubagentId())
	if err != nil {
		return nil, err
	}
	return &agentv1.TailResponse{Available: ok, Text: text, Truncated: truncated}, nil
}

func (s *service) SaveTree(ctx context.Context, request *agentv1.SaveTreeRequest) (*agentv1.SaveTreeResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetTree().GetSessionId())
	if err != nil {
		return nil, err
	}
	path, err := s.agent.saveTree(r, request.GetTree().GetSessionId(), request.GetTree())
	if err != nil {
		return nil, err
	}
	return &agentv1.SaveTreeResponse{Path: path}, nil
}

func (s *service) Trees(ctx context.Context, request *agentv1.TreesRequest) (*agentv1.TreesResponse, error) {
	r, err := s.agent.look(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	trees, counts := s.agent.treesOf(r, request.GetSessionId(), request.GetEvery(), int(request.GetLimit()))
	return &agentv1.TreesResponse{Trees: trees, Counts: counts}, nil
}

func (s *service) LoadTree(ctx context.Context, request *agentv1.LoadTreeRequest) (*agentv1.LoadTreeResponse, error) {
	profile, err := s.agent.profileOf(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	tree, err := s.agent.LoadTree(profile, request.GetPath())
	if err != nil {
		return nil, err
	}
	return &agentv1.LoadTreeResponse{Tree: tree}, nil
}
