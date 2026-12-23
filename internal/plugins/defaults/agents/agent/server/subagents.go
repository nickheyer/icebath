package server

import (
	"cmp"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum hops when walking up the spawn tree.
	treeHops = 8
	// Index file name for saved spawn trees per session.
	treesIndex = "_index.jsonl"
	// Timestamp layout for saved spawn tree file names (tree finish time).
	treeStamp = "20060102T150405"
)

// spawnTree tracks active subagents in this process in spawn order.
type spawnTree struct {
	mu   memlock.Lock
	live []*child
	// Paused spawn trees keyed by root run (paused trees reject new subagents).
	paused map[*run]bool
	// Short set numbers (e.g. "set 2"), keyed by session then delegation ID.
	sets map[string]map[string]int
	// Tracks whether the parallel-subagent cost warning has been emitted.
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

// remove deletes a finished subagent from the live list.
func (t *spawnTree) remove(c *child) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.live, c); i >= 0 {
		t.live = slices.Delete(t.live, i, i+1)
	}
}

// find returns the live subagent with id, or nil if not running.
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

// bySession returns the live subagent running the given session, or nil if none matches.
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

// setPaused pauses or resumes spawning new subagents for the tree containing r.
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

// isPaused reports whether the spawn tree containing r is paused.
func (t *spawnTree) isPaused(r *run) bool {
	top := r.root()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.paused[top]
}

// root returns the top-level run for r's spawn tree, returning r itself when it has no parent.
func (r *run) root() *run {
	if c := r.subagent(); c != nil {
		return c.root()
	}
	return r
}

// receipts returns the active receipt stream for r (child stream for subagents, turn stream for root sessions, or nil).
func (r *run) receipts() *workers.Stream {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.child != nil {
		return r.child.stream
	}
	return r.stream
}

// levels returns r's nesting depth in the spawn tree (root sessions are 0, direct subagents are 1).
// When writing through a receipt stream, depth is derived from the execution reservation depth in the store.
func (r *run) levels() int {
	if s := r.receipts(); s != nil {
		return workers.Depth(s.At().Execution)
	}
	if c := r.subagent(); c != nil {
		return c.depth
	}
	return 0
}

// treeLimit defines per-tree concurrency and nesting depth caps from the root session's settings (each >= 1).
type treeLimit struct {
	children, depth int
}

// limitOf returns the spawn tree limits from the root session's settings.
// Subagents inherit the root limits regardless of profile, matching store reservation enforcement.
func (a *Agent) limitOf(r *run) treeLimit {
	settings := a.settings(r.root())
	return treeLimit{children: max(a.maxChildren(settings), 1), depth: maxSpawnDepth(settings)}
}

// unpause clears the pause state for top after its session is released.
func (t *spawnTree) unpause(top *run) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.paused, top)
}

// tag returns an incrementing label (e.g. "set 2") for delegation within session.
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

// owns reports whether subagent c belongs to session's spawn tree (directly, via descendants, or via compression lineage).
// Direct ancestors are checked first so lineage is fetched only on miss.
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

// lineage returns session IDs in session's compression chain, covering subagents started before continuation.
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

// ancestry memoizes the session's compression lineage for a single call.
func (a *Agent) ancestry(ctx context.Context, session string) func() []string {
	return sync.OnceValue(func() []string { return a.lineage(ctx, session) })
}

// owned returns live subagents in session's spawn tree in spawn order.
func (a *Agent) owned(ctx context.Context, session string) []*child {
	return a.ownedBy(session, a.ancestry(ctx, session))
}

// ownedBy returns live subagents in session's spawn tree in spawn order using a memoized lineage lookup.
func (a *Agent) ownedBy(session string, lineage func() []string) []*child {
	var out []*child
	for _, c := range a.tree.snapshot() {
		if a.owns(c, session, lineage) {
			out = append(out, c)
		}
	}
	return out
}

// listed converts a live subagent to its API representation.
func (c *child) listed() *agentv1.LiveSubagent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &agentv1.LiveSubagent{Id: c.id, ParentId: c.parentID, Depth: int32(c.depth - 1), Goal: c.goal, DelegationId: c.delegation, Model: c.model,
		Started: timestamppb.New(c.started), Status: c.status, ToolCount: int32(c.tools), LastTool: c.tool, Steering: c.steering,
		Transcript: c.transcript.path, SessionId: c.session(), TaskIndex: int32(c.index), TaskCount: int32(c.count)}
}

// Subagents returns live subagents, pause state, spawn limits, and failed background delegations without acquiring the session run.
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

// subagentsOf collects live, failed, and waiting subagents plus spawn limits for r, fetching lineage lazily once if needed.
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
	// Running subagents come before queued ones, each in spawn order.
	slices.SortStableFunc(out.Subagents, func(x, y *agentv1.LiveSubagent) int {
		return cmp.Compare(rankOf(x.GetStatus()), rankOf(y.GetStatus()))
	})
	r.mu.Lock()
	out.Current = r.fanout.current(r.sessionID())
	r.mu.Unlock()
	out.Failed = a.async.failed(ctx, settings, session, lineage)
	for _, w := range a.waitingChildren(ctx, settings.Profile(), session, lineage) {
		if !live[w.id] {
			out.Waiting = append(out.Waiting, w.waiting())
		}
	}
	return out
}

// Outcomes returned when interrupting a subagent from a client.
const (
	interruptRequested = "interrupt_requested"
	interruptDismissed = "dismissed"
	interruptRecorded  = "stop_recorded"
)

// Interrupt stops a running subagent in session's spawn tree or cancels a waiting auto-resume, returning whether it was live and the outcome.
func (a *Agent) Interrupt(ctx context.Context, session, id string) (bool, string) {
	if r := a.serving(ctx, session); r != nil {
		return a.interruptRun(ctx, r, id)
	}
	lineage := a.ancestry(ctx, session)
	c := a.tree.find(id)
	if c == nil {
		return a.dismissSubagent(ctx, a.profileFor(ctx, session), session, lineage, id)
	}
	if !a.owns(c, session, lineage) || !c.interrupt("You stopped subagent “"+c.named()+"” in the app.") {
		return false, ""
	}
	return true, interruptRequested
}

// interruptRun stops a live subagent owned by r or dismisses a waiting auto-resume for it.
func (a *Agent) interruptRun(ctx context.Context, r *run, id string) (bool, string) {
	session := r.sessionID()
	lineage := a.ancestry(ctx, session)
	c := a.tree.find(id)
	if c == nil {
		return a.dismissSubagent(ctx, r.profileName(), session, lineage, id)
	}
	if !a.owns(c, session, lineage) || !c.interrupt("You stopped subagent “"+c.named()+"” in the app.") {
		return false, ""
	}
	return true, interruptRequested
}

// dismissSubagent cancels a waiting persisted auto-resume without touching live runs.
func (a *Agent) dismissSubagent(ctx context.Context, profile, session string, lineage func() []string, id string) (bool, string) {
	switch a.dismiss(ctx, profile, session, lineage, id) {
	case authority.Dismissed:
		return false, interruptDismissed
	case authority.DismissRecorded:
		return false, interruptRecorded
	}
	return false, ""
}

// Steer sends steering guidance to the active reply (or a single subagent when id is non-empty), returning any refusal reason.
func (a *Agent) Steer(ctx context.Context, session, id, text string) (bool, string) {
	if text = strings.TrimSpace(text); text == "" {
		return false, "Type a message to send to the agent first."
	}
	r, err := a.run(session)
	if err != nil {
		return false, rpcerr.Reason(ctx, err)
	}
	return a.steerRun(ctx, r, id, text)
}

// steerRun sends steering guidance to r's active reply (or a single subagent owned by r when id is non-empty), returning any refusal reason.
func (a *Agent) steerRun(ctx context.Context, r *run, id, text string) (bool, string) {
	if text = strings.TrimSpace(text); text == "" {
		return false, "Type a message to send to the agent first."
	}
	if id == "" {
		if !a.steerAll(ctx, r, text, false, "", "", byline{author: tools.AuthorOf(ctx)}) {
			return false, "No reply is running, so there is nothing to steer. Send the text as a message instead."
		}
		return true, ""
	}
	session := r.sessionID()
	c := a.tree.find(id)
	if c == nil || !a.owns(c, session, a.ancestry(ctx, session)) {
		return false, "That subagent is no longer running in this session."
	}
	return a.steerOne(r, c, text)
}

// Tail returns the live transcript text, availability, latest child session ID, running state, and any lookup error for subagent id.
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

// transcriptOf returns the latest stored session ID and transcript path for a finished subagent, or empty strings if absent.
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

// treeFolder validates session IDs used as directory names under spawn-trees.
var treeFolder = sessions.Filename{}

// treesRoot returns the spawn-trees directory for profile.
func treesRoot(cfg *config.Config, profile string) string {
	return filepath.Join(cfg.ProfileDir(profile), "spawn-trees")
}

// treesDir returns the session's spawn-trees directory and reports whether session is a valid directory name.
func (a *Agent) treesDir(profile, session string) (string, bool) {
	name, ok := treeFolder.For(session)
	return filepath.Join(treesRoot(a.config, profile), name), ok
}

// treeFolders registers per-session spawn-tree directories so delete/prune removes them while archive preserves them.
type treeFolders struct{}

// Stores returns nil because spawn-tree directories do not store sessions.
func (treeFolders) Stores() map[string]sessions.Store { return nil }

// Leaves returns the spawn-tree artifact layout for cfg's profile.
func (treeFolders) Leaves(cfg *config.Config) []sessions.Artifacts {
	return []sessions.Artifacts{{Dir: treesRoot(cfg, cfg.Profile()), Folders: []sessions.Filename{treeFolder}}}
}

// saveTree writes the finished spawn tree to the session's current profile directory, falling back to r's profile if the store is unreadable.
// Only the server writes spawn trees: the fan-out of each reply is saved when it ends (spawntrees.go).
func (a *Agent) saveTree(r *run, session string, tree *agentv1.SpawnTree) (string, error) {
	// Read r's profile before taking the write lock so profile moves serialize cleanly.
	return a.saveTreeIn(r.profileName(), session, tree)
}

// saveTreeIn is saveTree for a caller that already read the profile of the session's run, such as one holding the run's lock.
func (a *Agent) saveTreeIn(profile, session string, tree *agentv1.SpawnTree) (string, error) {
	if len(tree.GetSubagents()) == 0 {
		return "", connect.NewError(connect.CodeInvalidArgument, "There were no subagents, so nothing was saved.")
	}
	if _, ok := treeFolder.For(session); !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, "This session id can't be a folder name in the spawn-trees folder, so the subagent "+
			"tree was not saved.")
	}
	// Serialize against profile moves and write into the session's latest profile directory.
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

// Trees lists saved spawn trees (and subagent counts) for the session or entire profile, newest first, without locking the session.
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

// treeFile holds metadata for one saved spawn-tree file during listing.
type treeFile struct {
	path string
	// Cached file version and settle state (fsx.Settled) prior to reading.
	version string
	settled bool
	stamp   time.Time
	name    string
	named   bool
	listing *treeListing
}

// treesOf lists saved spawn trees for the session or profile, newest first, with subagent counts.
// Uncached files are scanned newest-filename-first and early-stopped once limit is met, falling back to a full scan if any filename timestamp mismatches its tree.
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
	// Treat non-positive limits as unlimited.
	if limit <= 0 {
		limit = math.MaxInt
	}
	call := a.listings.begin()
	defer a.listings.end(call)
	// Preserve directory/filename scan order for deterministic tie-breaking.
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
	// Finish timestamps of trees seen so far, newest first, capped at limit.
	var newest []time.Time
	known := func(tree *agentv1.SpawnTree) {
		finished := tree.GetFinished().AsTime()
		at, _ := slices.BinarySearchFunc(newest, finished, func(kept, target time.Time) int { return target.Compare(kept) })
		if newest = slices.Insert(newest, at, finished); len(newest) > limit {
			newest = newest[:limit]
		}
	}
	misnamed := false
	// Reports whether a timestamped file's tree finished in a different second than its filename.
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

// stampOf parses the finish timestamp from a saved tree's filename.
func stampOf(path string) (time.Time, string, bool) {
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	at, err := time.Parse(treeStamp, name)
	if err != nil || at.Format(treeStamp) != name {
		return time.Time{}, "", false
	}
	return at, name, true
}

// Maximum cached tree listings before unreferenced entries are evicted.
const treeListingsKept = 1024

// treeListing caches a parsed tree summary (without subagents) for a specific file version.
type treeListing struct {
	version string
	// Tree summary without subagents, plus its subagent count (tree is nil if unreadable).
	tree  *agentv1.SpawnTree
	count int32
	// Most recent listing call ID that touched this entry.
	seen uint64
}

// treeListings caches settled tree summaries by file path until their file version changes.
type treeListings struct {
	mu    memlock.Lock
	files map[string]*treeListing
	calls uint64
}

// begin allocates a sequence ID for a tree listing scan.
func (l *treeListings) begin() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.calls
}

// kept returns the cached listing for path if settled and matching version, or nil.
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

// read parses path and caches the listing if settled.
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

// end evicts cached entries untouched by call once the cache exceeds treeListingsKept.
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

// LoadTree reads a saved spawn tree after verifying the path stays within profile's spawn-trees directory.
func (a *Agent) LoadTree(profile, path string) (*agentv1.SpawnTree, error) {
	resolved, err := fsx.Real(path)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, "The saved subagent tree could not be opened. "+strs.Full(err.Error()))
	}
	trees, err := fsx.Real(treesRoot(a.config, profile))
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

// maxSpawnDepth returns the configured maximum subagent depth, clamped to >= 1.
func maxSpawnDepth(settings *config.Config) int {
	n := settings.GetInt(delegationconfig.MaxSpawnDepth)
	if n < 1 {
		log.Warn().Msgf("Subagent depth %d is below the floor 1, so 1 is used", n)
		return 1
	}
	return n
}

// maxChildren returns the configured maximum concurrent subagents and background delegations (>= 1).
func maxChildren(settings *config.Config) int {
	return settings.GetInt(delegationconfig.MaxConcurrent)
}

func (s *service) Subagents(ctx context.Context, request *agentv1.SubagentsRequest) (*agentv1.SubagentsResponse, error) {
	r, err := s.agent.look(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.agent.subagentsOf(ctx, r, r.sessionID()), nil
}

// Interrupt stops a live subagent or dismisses a waiting auto-resume, using the store when another process owns the session, once per
// request ID.
func (s *service) Interrupt(ctx context.Context, request *agentv1.InterruptRequest) (*agentv1.InterruptResponse, error) {
	return once(ctx, s.agent, &s.keyed.interrupt, request.GetProfile(), request.GetRequestId(),
		[]string{request.GetSessionId(), request.GetSubagentId()}, func(ctx context.Context) (*agentv1.InterruptResponse, error) {
			session, crossed, err := s.agent.currentSession(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			if crossed {
				return nil, continuedElsewhere()
			}
			id := session.GetId()
			r := s.agent.serving(ctx, id)
			if r == nil {
				// Stopping a subagent or dismissing a pending resume for an unheld session follows the same ownership checks as ending it.
				if err := s.agent.mayEndUnheld(ctx, id, server.WindowID(ctx)); err != nil {
					return nil, err
				}
				found, outcome := s.agent.dismissSubagent(ctx, session.GetProfile(), id, s.agent.ancestry(ctx, id), request.GetSubagentId())
				return &agentv1.InterruptResponse{Found: found, Outcome: outcome}, nil
			}
			if r.profileName() != session.GetProfile() {
				return nil, continuedElsewhere()
			}
			r, err = s.agent.gate(ctx, request.GetProfile(), r.sessionID())
			if err != nil {
				return nil, err
			}
			found, outcome := s.agent.interruptRun(ctx, r, request.GetSubagentId())
			return &agentv1.InterruptResponse{Found: found, Outcome: outcome}, nil
		})
}

// Steer sends steering guidance to the active reply, rejecting the call when another process owns the session, once per request ID.
func (s *service) Steer(ctx context.Context, request *agentv1.SteerRequest) (*agentv1.SteerResponse, error) {
	request.Text = pasted.Sanitize(request.GetText())
	return once(ctx, s.agent, &s.keyed.steer, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.SteerResponse, error) {
			session, crossed, err := s.agent.currentSession(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			if crossed {
				return nil, continuedElsewhere()
			}
			id := session.GetId()
			r := s.agent.serving(ctx, id)
			if r == nil {
				if err := s.agent.elsewhere(id); err != nil {
					return nil, err
				}
				return &agentv1.SteerResponse{Reason: "No reply is running, so there is nothing to steer. Send the text as a message instead."}, nil
			}
			if r.profileName() != session.GetProfile() {
				return nil, continuedElsewhere()
			}
			r, err = s.agent.gate(ctx, request.GetProfile(), r.sessionID())
			if err != nil {
				return nil, err
			}
			queued, reason := s.agent.steerRun(ctx, r, request.GetSubagentId(), request.GetText())
			if queued {
				s.agent.touch(server.WindowID(ctx), r.sessionID())
			}
			return &agentv1.SteerResponse{Queued: queued, Reason: reason}, nil
		})
}

func (s *service) Pause(ctx context.Context, request *agentv1.PauseRequest) (*agentv1.PauseResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	paused := s.agent.tree.setPaused(r, request.GetPaused())
	// Unpause any auto-resume queued while paused.
	if !paused {
		s.agent.async.auto.freed()
	}
	return &agentv1.PauseResponse{Paused: paused}, nil
}

func (s *service) Tail(ctx context.Context, request *agentv1.TailRequest) (*agentv1.TailResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	text, ok, child, running, err := s.agent.Tail(ctx, id, request.GetSubagentId())
	if err != nil {
		return nil, err
	}
	return &agentv1.TailResponse{Available: ok, Text: text, ChildSessionId: child, Running: running}, nil
}

func (s *service) Trees(ctx context.Context, request *agentv1.TreesRequest) (*agentv1.TreesResponse, error) {
	r, err := s.agent.look(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	trees, counts := s.agent.treesOf(r, r.sessionID(), request.GetEvery(), int(request.GetLimit()))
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
