package server

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Hops a walk up the spawn tree takes before it gives up
	treeHops = 8
	// File name for the index of spawn trees kept for a session
	treesIndex = "_index.jsonl"
	// Time layout for a kept spawn tree's file name: the second the tree finished
	treeStamp = "20060102T150405"
)

// A spawnTree holds the subagents running in this process, in the order they were spawned.
type spawnTree struct {
	mu   memlock.Lock
	live []*child
	// Paused spawn trees, keyed by the run at the top of each tree. A paused tree refuses new subagents
	paused map[*run]bool
	// Short set numbers like set 2, keyed by session and then by delegation id
	sets map[string]map[string]int
	// A warning about the cost of many parallel subagents was given
	warned bool
}

func newSpawnTree() *spawnTree {
	t := &spawnTree{sets: map[string]map[string]int{}, paused: map[*run]bool{}}
	t.mu.Named("spawns")
	return t
}

func (t *spawnTree) add(c *child) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.live = append(t.live, c)
}

// remove takes the finished subagent off the live list.
func (t *spawnTree) remove(c *child) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.live, c); i >= 0 {
		t.live = slices.Delete(t.live, i, i+1)
	}
}

// Live subagent with the id, nil when none runs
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

// Live subagent running the given session, nil when none does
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

// Refuses or allows new subagents in the spawn tree the session's run belongs to. Other trees keep their own state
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

// Whether the spawn tree the run belongs to refuses new subagents
func (t *spawnTree) isPaused(r *run) bool {
	top := r.root()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.paused[top]
}

// Run at the top of the spawn tree this run belongs to. A run with no parent is its own top
func (r *run) root() *run {
	if c := r.subagent(); c != nil {
		return c.root()
	}
	return r
}

// receipts returns the receipt stream the work of the run writes through now: the stream of the subagent's own execution for the run of
// a subagent, the stream of the running turn for a session's own agent, and nil while no turn of the run writes through one
func (r *run) receipts() *workers.Stream {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.child != nil {
		return r.child.stream
	}
	return r.stream
}

// levels returns how many levels of subagents lie above the agent of the run: 0 for a session's own agent, 1 for its subagents. While the
// run writes through a stream, the count is the one the store counts too, the reservations in the id of the execution the stream writes
// under
func (r *run) levels() int {
	if s := r.receipts(); s != nil {
		return workers.Depth(s.At().Execution)
	}
	if c := r.subagent(); c != nil {
		return c.depth
	}
	return 0
}

// treeLimit is what the settings of the session at the top of a spawn tree allow each agent of the tree: the subagents one agent runs at
// once, and the levels of subagents below the session's own agent. Each is at least one
type treeLimit struct {
	children, depth int
}

// limitOf returns the limits of the spawn tree the run belongs to, read from the settings of the session at its top. A subagent never
// raises the limits of its tree, whatever profile it runs on, and the store counts the reservations of every agent of the tree against
// these limits
func (a *Agent) limitOf(r *run) treeLimit {
	settings := a.settings(r.root())
	return treeLimit{children: max(a.maxChildren(settings), 1), depth: maxSpawnDepth(settings)}
}

// Forgets the pause on a spawn tree after the agent released its top session
func (t *spawnTree) unpause(top *run) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.paused, top)
}

// Short tag for a delegation within its session, like set 2. Tags count up in the order the session's delegations arrive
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

// Whether the subagent belongs to the session's spawn tree: the session started it, or a subagent below the session did, or a session in
// the session's compression chain did. The owners above the subagent are walked first, so the chain is read only when none of them is
// the session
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

// Sessions in the compression chain the session belongs to, for subagents started before it continued in a new session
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

// Reads the session's compression chain from the store on first use and reuses it within a single call
func (a *Agent) ancestry(ctx context.Context, session string) func() []string {
	return sync.OnceValue(func() []string { return a.lineage(ctx, session) })
}

// Live subagents in the session's spawn tree, in spawn order
func (a *Agent) owned(ctx context.Context, session string) []*child {
	return a.ownedBy(session, a.ancestry(ctx, session))
}

// Live subagents in the session's spawn tree, in spawn order. The lineage function supplies the compression chain, read once per call
func (a *Agent) ownedBy(session string, lineage func() []string) []*child {
	var out []*child
	for _, c := range a.tree.snapshot() {
		if a.owns(c, session, lineage) {
			out = append(out, c)
		}
	}
	return out
}

// A live subagent in the form the spawn tree lists
func (c *child) listed() *agentv1.LiveSubagent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &agentv1.LiveSubagent{Id: c.id, ParentId: c.parentID, Depth: int32(c.depth - 1), Goal: c.goal, DelegationId: c.delegation, Model: c.model,
		Started: timestamppb.New(c.started), Status: c.status, ToolCount: int32(c.tools), LastTool: c.tool, Steering: c.steering,
		Transcript: c.transcript.path, SessionId: c.session(), TaskIndex: int32(c.index), TaskCount: int32(c.count)}
}

// Live subagents in the session's spawn tree, with the pause, the limits and the session's failed background delegations. A look that
// never takes the session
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

// Live subagents in the spawn tree for the run's session, with the pause, the limits, the session's failed background delegations and
// the subagents that wait for an automatic resume. The compression chain is read once for all of them, and only when one of them needs it
func (a *Agent) subagentsOf(ctx context.Context, r *run, session string) *agentv1.SubagentsResponse {
	settings := a.settings(r)
	limit := a.limitOf(r)
	out := &agentv1.SubagentsResponse{Paused: a.tree.isPaused(r), MaxSpawnDepth: int32(limit.depth),
		MaxConcurrentChildren: int32(limit.children)}
	lineage := a.ancestry(ctx, session)
	live := map[string]bool{}
	for _, c := range a.ownedBy(session, lineage) {
		out.Subagents = append(out.Subagents, c.listed())
		live[c.id] = true
	}
	out.Failed = a.async.failed(ctx, settings, session, lineage)
	for _, w := range a.waitingChildren(ctx, settings.Profile(), session, lineage) {
		if !live[w.id] {
			out.Waiting = append(out.Waiting, w.waiting())
		}
	}
	return out
}

// Outcomes of a stop of a subagent from a window
const (
	interruptRequested = "interrupt_requested"
	interruptDismissed = "dismissed"
	interruptRecorded  = "stop_recorded"
)

// Stops one subagent in the session's spawn tree, or cancels the automatic resume of one that waits for it. Reports whether it was still
// running, and what the stop did: interrupt_requested for a running one, dismissed for one that waited to resume and no longer will,
// stop_recorded for one whose continue of the session is starting, which then ends stopped, and empty for none of the session's
func (a *Agent) Interrupt(ctx context.Context, session, id string) (bool, string) {
	lineage := a.ancestry(ctx, session)
	c := a.tree.find(id)
	if c == nil {
		switch a.dismiss(ctx, a.profileFor(ctx, session), session, lineage, id) {
		case authority.Dismissed:
			return false, interruptDismissed
		case authority.DismissRecorded:
			return false, interruptRecorded
		}
		return false, ""
	}
	if !a.owns(c, session, lineage) || !c.interrupt("You stopped subagent “"+c.named()+"” in the app.") {
		return false, ""
	}
	return true, interruptRequested
}

// Sends the user's guidance to the running reply. The session's agent and every subagent under it read the guidance at their next step,
// or only the subagent with the given id when one is given. Returns the reason when the guidance is refused, and a failure to reach the
// session reads in the request's language
func (a *Agent) Steer(ctx context.Context, session, id, text string) (bool, string) {
	if text = strings.TrimSpace(text); text == "" {
		return false, "Type a message to send to the agent first."
	}
	r, err := a.run(session)
	if err != nil {
		return false, rpcerr.Reason(ctx, err)
	}
	if id == "" {
		if !a.steerAll(ctx, r, text, false, "", "", byline{author: authorOf(ctx)}) {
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

// Tail returns the full live transcript of a subagent the session's spawn tree runs or ran, and false when the subagent did not leave one,
// with the stored session the subagent runs or ran in last, empty when none is found, and whether it still runs. A client reads the
// subagent's whole conversation through that session.
func (a *Agent) Tail(ctx context.Context, session, id string) (string, bool, string, bool, error) {
	path, child, running := "", "", false
	lineage := a.ancestry(ctx, session)
	if c := a.tree.find(id); c != nil && a.owns(c, session, lineage) {
		path, child, running = c.transcript.path, c.session(), true
	} else {
		var err error
		if child, path, err = a.transcriptOf(ctx, session, id, lineage); err != nil {
			return "", false, "", false, err
		}
	}
	if path == "" {
		return "", false, child, running, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, child, running, nil
	}
	return strings.ToValidUTF8(string(data), "�"), true, child, running, nil
}

// transcriptOf returns the stored session a finished subagent of the session's spawn tree ran in last (childSession), and the live
// transcript the subagent kept, which every segment of its conversation names. Both are empty when no such session is stored
func (a *Agent) transcriptOf(ctx context.Context, session, id string, lineage func() []string) (string, string, error) {
	child, err := a.childSession(ctx, session, id, lineage)
	if err != nil || child == "" {
		return "", "", err
	}
	store, err := a.store()
	if err != nil {
		return "", "", err
	}
	record, err := store.Get(ctx, child)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return "", "", nil
	case err != nil:
		return "", "", err
	}
	return child, record.GetTranscriptPath(), nil
}

// treeFolder is the name rule for the folder in the spawn-trees folder where each session keeps its spawn trees: the session id itself
var treeFolder = sessions.Filename{}

// treesRoot returns the spawn-trees folder in the profile folder, with a folder for each session that kept spawn trees
func treesRoot(cfg *config.Config, profile string) string {
	return filepath.Join(cfg.ProfileDir(profile), "spawn-trees")
}

// treesDir returns the folder where the session keeps its spawn trees, and false when the session id can't be a folder name in the
// spawn-trees folder: an empty id, the id ., and an id with a separator or a parent step
func (a *Agent) treesDir(profile, session string) (string, bool) {
	name, ok := treeFolder.For(session)
	return filepath.Join(treesRoot(a.config, profile), name), ok
}

// treeFolders declares the spawn tree folder that each session keeps, so the folder and every tree in it go when a delete or a prune
// removes the session. An archive keeps the folder
type treeFolders struct{}

// Stores returns an empty map, because the spawn tree folders do not keep sessions.
func (treeFolders) Stores() map[string]sessions.Store { return nil }

// Leaves returns the layout for the spawn tree folders in the profile that cfg sets.
func (treeFolders) Leaves(cfg *config.Config) []sessions.Artifacts {
	return []sessions.Artifacts{{Dir: treesRoot(cfg, cfg.Profile()), Folders: []sessions.Filename{treeFolder}}}
}

// Keeps a finished spawn tree for the session. A tree saved again under the same time keeps its single index entry
func (a *Agent) SaveTree(session string, tree *agentv1.SpawnTree) (string, error) {
	r, err := a.run(session)
	if err != nil {
		return "", err
	}
	return a.saveTree(r, session, tree)
}

// Keeps a finished spawn tree for the run's session, in the folder of the profile that the store has for the session at the save. The
// run's profile stands in when the store can't be read, and a session that the store does not have any more keeps no tree
func (a *Agent) saveTree(r *run, session string, tree *agentv1.SpawnTree) (string, error) {
	if len(tree.GetSubagents()) == 0 {
		return "", connect.NewError(connect.CodeInvalidArgument, "There were no subagents, so nothing was saved.")
	}
	if _, ok := treeFolder.For(session); !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, "This session id can't be a folder name in the spawn-trees folder, so the subagent "+
			"tree was not saved.")
	}
	// The run's profile is read before the hold, so no lock of the run is taken while a move waits for the save
	profile := r.profileName()
	// A move to another profile waits for the save, and the tree goes to the profile that has the session now
	defer a.sessions.Writing()()
	if store, err := a.store(); err == nil {
		record, err := store.Get(a.ctx, session)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			return "", connect.NewError(connect.CodeNotFound, "This session was deleted, so the subagent tree was not saved.")
		case err == nil:
			profile = record.GetProfile()
		}
	}
	dir, _ := a.treesDir(profile, session)
	if tree.Finished == nil {
		tree.Finished = timestamppb.Now()
	}
	tree.SessionId = session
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

// Spawn trees kept for the session, or for every session in its profile, newest first, with a subagent count for each tree. A look that
// never takes the session, reading the store under the caller's context
func (a *Agent) Trees(ctx context.Context, session string, every bool, limit int) ([]*agentv1.SpawnTree, []int32, error) {
	r := a.here(session)
	if r == nil {
		store, err := a.store()
		if err != nil {
			return nil, nil, err
		}
		record, err := store.Get(ctx, session)
		if err != nil {
			return nil, nil, err
		}
		r = a.detached(record)
	}
	trees, counts := a.treesOf(r, session, every, limit)
	return trees, counts, nil
}

// A kept spawn tree file found by a listing: its path, the result of one look at it, the second its name gives for the tree's finish,
// and its listing after the file is read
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

// Spawn trees kept for the run's session, or for every session in its profile, newest first, with a subagent count for each tree. A file
// is read only when no listing kept from an earlier read matches its current version, and only when its tree may make the list. SaveTree
// gives each file the name of the second its tree finished, so files are taken newest name first. Once the list is full, a file named
// for a second that ends before the oldest listed tree finished is skipped. When a read tree's finish time differs from its file name,
// the names can't be trusted, and every file is read
func (a *Agent) treesOf(r *run, session string, every bool, limit int) ([]*agentv1.SpawnTree, []int32) {
	profile := r.profileName()
	root := treesRoot(a.config, profile)
	var dirs []string
	if dir, ok := a.treesDir(profile, session); ok {
		dirs = append(dirs, dir)
	}
	if every {
		dirs = nil
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(root, e.Name()))
			}
		}
	}
	// Without a limit, every kept tree is listed
	if limit <= 0 {
		limit = math.MaxInt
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
	// Finish times of the trees known so far, newest first, up to the list's limit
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

// Parses the second a kept tree's file name gives for its finish, with the name itself. False when the name is not a time in that layout
func stampOf(path string) (time.Time, string, bool) {
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	at, err := time.Parse(treeStamp, name)
	if err != nil || at.Format(treeStamp) != name {
		return time.Time{}, "", false
	}
	return at, name, true
}

// Listing count past which a call drops the listings it did not look at
const treeListingsKept = 1024

// A kept spawn tree in the form the list shows, read from its file, with the size and time the file had at that read
type treeListing struct {
	version string
	// The tree without its subagents, and the subagent count. nil when the file has no readable tree
	tree  *agentv1.SpawnTree
	count int32
	// Call that last looked at it
	seen uint64
}

// Listings read so far, by file path. A listing stays valid while its file keeps the version it had at the read. Only listings of
// settled files are kept
type treeListings struct {
	mu    memlock.Lock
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

// The file's kept listing, when it was read at the version found now. nil when no listing was kept for that version, or the file changed
// a moment ago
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

// Drops the listings the call did not look at, once more files are kept than the cap allows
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

// Loads a kept spawn tree in the profile. A path outside the profile's spawn trees is refused
func (a *Agent) LoadTree(profile, path string) (*agentv1.SpawnTree, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "The saved subagent tree could not be opened. "+strs.Full(err.Error()))
	}
	trees, err := filepath.EvalSymlinks(treesRoot(a.config, profile))
	if err != nil || !fsx.Within(resolved, trees) {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("%s is not a saved subagent tree in profile %s, so it can't be opened.", resolved,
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

// Most subagents per call, and most background delegations at once, that the settings allow. The setting is at least one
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

// Stops one subagent in the session, or cancels the automatic resume of one that waits for it. Only the process running the session runs
// its subagents; where no process runs it, only a waiting one is left to cancel, which the store does
func (s *service) Interrupt(ctx context.Context, request *agentv1.InterruptRequest) (*agentv1.InterruptResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if s.agent.here(request.GetSessionId()) == nil {
		if err := s.agent.elsewhere(request.GetSessionId()); err != nil {
			return nil, err
		}
	} else if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	found, outcome := s.agent.Interrupt(ctx, request.GetSessionId(), request.GetSubagentId())
	return &agentv1.InterruptResponse{Found: found, Outcome: outcome}, nil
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
	paused := s.agent.tree.setPaused(r, request.GetPaused())
	// A resume the pause held back may start now
	if !paused {
		s.agent.async.auto.freed()
	}
	return &agentv1.PauseResponse{Paused: paused}, nil
}

func (s *service) Tail(ctx context.Context, request *agentv1.TailRequest) (*agentv1.TailResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	text, ok, child, running, err := s.agent.Tail(ctx, request.GetSessionId(), request.GetSubagentId())
	if err != nil {
		return nil, err
	}
	return &agentv1.TailResponse{Available: ok, Text: text, ChildSessionId: child, Running: running}, nil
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
