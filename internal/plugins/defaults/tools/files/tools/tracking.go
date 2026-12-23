package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Per-session tracking limits and repeat thresholds.
const (
	dedupCap       = 1000
	stampsCap      = 1000
	baselineCap    = 1000
	missingCap     = 500
	missingTTL     = 60 * time.Second
	failuresCap    = 64
	coverageCap    = 256
	readsCap       = 4096
	writersCap     = 4096
	writersPerPath = 16
	writerTTL      = time.Hour
	repeatsBlock   = 4
	repeatsWarn    = 3
)

// ordered is an insertion-ordered bounded map that evicts oldest entries first.
type ordered[K comparable, V any] struct {
	m   map[K]*slot[V]
	seq uint64
}

type slot[V any] struct {
	v   V
	seq uint64
}

func newOrdered[K comparable, V any]() *ordered[K, V] {
	return &ordered[K, V]{m: map[K]*slot[V]{}}
}

func (o *ordered[K, V]) get(k K) (V, bool) {
	if s, ok := o.m[k]; ok {
		return s.v, true
	}
	var zero V
	return zero, false
}

func (o *ordered[K, V]) has(k K) bool { _, ok := o.m[k]; return ok }

// set stores v under k while preserving insertion order for existing keys.
func (o *ordered[K, V]) set(k K, v V) {
	if s, ok := o.m[k]; ok {
		s.v = v
		return
	}
	o.seq++
	o.m[k] = &slot[V]{v, o.seq}
}

func (o *ordered[K, V]) del(k K) { delete(o.m, k) }

func (o *ordered[K, V]) clear() { o.m = map[K]*slot[V]{} }

// cap evicts the oldest entries until at most limit remain.
func (o *ordered[K, V]) cap(limit int) {
	for len(o.m) > limit {
		var oldest K
		seq := ^uint64(0)
		for k, s := range o.m {
			if s.seq < seq {
				oldest, seq = k, s.seq
			}
		}
		delete(o.m, oldest)
	}
}

func (o *ordered[K, V]) keys() []K {
	out := make([]K, 0, len(o.m))
	for k := range o.m {
		out = append(out, k)
	}
	return out
}

// fileMeta captures a file's stat version (fsx.Version) and permission mode.
type fileMeta struct {
	version string
	mode    os.FileMode
}

// fileVersion pairs a file's stat metadata with its SHA-256 content digest.
type fileVersion struct {
	meta   fileMeta
	digest [32]byte
}

func (v fileVersion) sha() string { return hex.EncodeToString(v.digest[:]) }

// metadata returns the current fileMeta for path, or false if missing.
func metadata(path string) (fileMeta, bool) {
	meta, ok, _ := metadataSettled(path)
	return meta, ok
}

// metadataSettled returns fileMeta for path and whether its mtime has settled (fsx.Settled) for safe deduplication.
func metadataSettled(path string) (fileMeta, bool, bool) {
	version, settled := fsx.Settled(path)
	fi, err := os.Stat(path)
	if err != nil || version == "" {
		return fileMeta{}, false, false
	}
	return fileMeta{version: version, mode: fi.Mode()}, true, settled
}

// versionOf returns fsx.Version for path, or false if unavailable.
func versionOf(path string) (string, bool) {
	version := fsx.Version(path)
	return version, version != ""
}

// openRegular opens a regular file non-blockingly without dropping in-process SQLite POSIX fcntl locks, returning (nil, nil) if missing.
func openRegular(path string) (*sqlitex.RegularFile, error) {
	f, _, err := sqlitex.OpenRegular(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		if errors.Is(err, sqlitex.ErrNotRegular) {
			return nil, errNotRegular
		}
		return nil, err
	}
	return f, nil
}

// readVersion hashes a regular file and returns its fileVersion only if metadata remained unchanged throughout.
func readVersion(path string) (fileVersion, bool) {
	before, ok := metadata(path)
	if !ok {
		return fileVersion{}, false
	}
	f, err := openRegular(path)
	if err != nil || f == nil {
		return fileVersion{}, false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fileVersion{}, false
	}
	if after, ok := metadata(path); !ok || after != before {
		return fileVersion{}, false
	}
	v := fileVersion{meta: before}
	copy(v.digest[:], h.Sum(nil))
	return v, true
}

type dedupKey struct {
	path          string
	offset, limit int
}

type missingKey struct{ op, path string }

type missingEntry struct {
	at     time.Time
	result string
}

// coverage tracks read line ranges and redaction status for a single fileVersion.
type coverage struct {
	version  fileVersion
	ranges   [][2]int
	redacted bool
}

// stamp records when a session last read a path, its version, and whether the read was partial.
type stamp struct {
	version string
	at      time.Time
	partial bool
}

// writer identifies the session that most recently wrote a path.
type writer struct {
	session string
	at      time.Time
	seq     uint64
}

// track stores per-session and per-lease read, write, and deduplication state.
type track struct {
	cfg     *config.Config
	session string
	lease   string
	// Most recent read or search key and its consecutive repeat count.
	lastKey     string
	consecutive int
	// Deduplication state: cached metadata, post-compaction served flags, and stub counts.
	dedup  *ordered[dedupKey, fileMeta]
	served *ordered[dedupKey, struct{}]
	hits   *ordered[dedupKey, int]
	// Last observed file version per path.
	stamps   *ordered[string, string]
	coverage *ordered[string, *coverage]
	// Full-file read baselines for write_file and SHA-256 digests from blind patches.
	baselines *ordered[string, fileVersion]
	blind     *ordered[string, string]
	missing   *ordered[missingKey, missingEntry]
	failures  *ordered[string, int]
	reads     *ordered[string, stamp]
}

func newTrack(cfg *config.Config, session, lease string) *track {
	return &track{
		cfg: cfg, session: session, lease: lease,
		dedup: newOrdered[dedupKey, fileMeta](), served: newOrdered[dedupKey, struct{}](), hits: newOrdered[dedupKey, int](),
		stamps: newOrdered[string, string](), coverage: newOrdered[string, *coverage](), baselines: newOrdered[string, fileVersion](),
		blind: newOrdered[string, string](), missing: newOrdered[missingKey, missingEntry](), failures: newOrdered[string, int](),
		reads: newOrdered[string, stamp](),
	}
}

// trim enforces size caps across all per-session maps.
func (t *track) trim() {
	t.dedup.cap(dedupCap)
	t.hits.cap(dedupCap)
	t.served.cap(dedupCap)
	t.stamps.cap(stampsCap)
	t.coverage.cap(stampsCap)
	t.baselines.cap(baselineCap)
	t.blind.cap(baselineCap)
	t.missing.cap(missingCap)
	t.reads.cap(readsCap)
}

// repeat increments the consecutive repeat count for key, resetting on a different key.
func (t *track) repeat(key string) int {
	if t.lastKey == key {
		t.consecutive++
	} else {
		t.lastKey, t.consecutive = key, 1
	}
	return t.consecutive
}

// trackKey scopes a file tracker to one profile, session, and leased terminal environment.
type trackKey struct {
	profile string
	session string
	lease   string
}

func makeTrackKey(cfg *config.Config, session, lease string) trackKey {
	if session == "" {
		session = "default"
	}
	return trackKey{profile: cfg.Profile(), session: session, lease: lease}
}

// writerKey scopes cross-session write attribution to a single profile and resolved path.
type writerKey struct {
	profile string
	path    string
}

// memory coordinates per-session file trackers, cross-session writers, and path locks.
type memory struct {
	mu       sync.Mutex
	sessions map[trackKey]*track
	writers  map[writerKey][]writer
	oldest   time.Time
	seq      uint64
	lockMu   sync.Mutex
	locks    map[string]*pathLock
}

type pathLock struct {
	mu    sync.Mutex
	users int
}

func newMemory() *memory {
	return &memory{sessions: map[trackKey]*track{}, writers: map[writerKey][]writer{}, locks: map[string]*pathLock{}}
}

// track returns or creates the tracker for cfg, session, and lease. Caller must hold m.mu.
func (m *memory) track(cfg *config.Config, session, lease string) *track {
	key := makeTrackKey(cfg, session, lease)
	t := m.sessions[key]
	if t == nil {
		t = newTrack(cfg, key.session, lease)
		m.sessions[key] = t
	}
	return t
}

// tracksFor returns all active trackers belonging to cfg and session across leased environments.
func (m *memory) tracksFor(cfg *config.Config, session string) []*track {
	if session == "" {
		session = "default"
	}
	profile := cfg.Profile()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*track
	for key, t := range m.sessions {
		if key.profile == profile && key.session == session {
			out = append(out, t)
		}
	}
	return out
}

// forget removes a session tracker while retaining recent writer history for concurrent sibling attribution.
func (m *memory) forget(key trackKey) {
	delete(m.sessions, key)
}

// sweep removes trackers whose leased terminal environments have closed and prunes expired writer records.
func (m *memory) sweep(kept func(t *track) bool) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, t := range m.sessions {
		if !kept(t) {
			m.forget(key)
		}
	}
	m.pruneWritersLocked(now)
}

// drop removes all session trackers and writer records belonging to profile.
func (m *memory) drop(profile string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.sessions {
		if key.profile == profile {
			m.forget(key)
		}
	}
	for key := range m.writers {
		if key.profile == profile {
			delete(m.writers, key)
		}
	}
	if len(m.writers) == 0 {
		m.oldest = time.Time{}
	}
}

// pruneWritersLocked drops writer records older than writerTTL. Caller must hold m.mu.
func (m *memory) pruneWritersLocked(now time.Time) {
	if m.oldest.IsZero() || now.Sub(m.oldest) <= writerTTL {
		return
	}
	var next time.Time
	for key, list := range m.writers {
		kept := list[:0]
		for _, w := range list {
			if now.Sub(w.at) <= writerTTL {
				kept = append(kept, w)
				if next.IsZero() || w.at.Before(next) {
					next = w.at
				}
			}
		}
		if len(kept) == 0 {
			delete(m.writers, key)
		} else {
			m.writers[key] = kept
		}
	}
	m.oldest = next
}

// lock acquires a per-path mutex and returns an unlock function.
func (m *memory) lock(path string) func() {
	m.lockMu.Lock()
	l := m.locks[path]
	if l == nil {
		l = &pathLock{}
		m.locks[path] = l
	}
	l.users++
	m.lockMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.lockMu.Lock()
		if l.users--; l.users <= 0 {
			delete(m.locks, path)
		}
		m.lockMu.Unlock()
	}
}

// lockAll acquires path locks in sorted order to avoid deadlocks and returns a release function.
func (m *memory) lockAll(paths []string) func() {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var releases []func()
	for _, p := range sorted {
		if p != "" {
			releases = append(releases, m.lock(p))
		}
	}
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
}

// cachedMissing returns a cached missing-path error while within TTL and, on host files, while the path remains absent.
func (m *memory) cachedMissing(t *track, op, path string, host bool) (string, bool) {
	m.mu.Lock()
	entry, ok := t.missing.get(missingKey{op, path})
	if ok && time.Since(entry.at) > missingTTL {
		t.missing.del(missingKey{op, path})
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return "", false
	}
	if host && fsx.Exists(path) {
		m.mu.Lock()
		t.missing.del(missingKey{op, path})
		m.mu.Unlock()
		return "", false
	}
	return entry.result, true
}

// rememberMissing caches a missing-path error result for subsequent calls within missingTTL.
func (m *memory) rememberMissing(t *track, op, path, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.missing.set(missingKey{op, path}, missingEntry{time.Now(), result})
	t.trim()
}

// other resets consecutive repeat counters, stub counts, and missing-path caches.
func (m *memory) other(t *track) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.lastKey, t.consecutive = "", 0
	t.hits.clear()
	t.missing.clear()
}

// compacted clears stub eligibility after context compaction and drops baselines for files changed on disk.
func (m *memory) compacted(t *track) {
	m.mu.Lock()
	t.hits.clear()
	t.served.clear()
	baselines := map[string]fileVersion{}
	for _, path := range t.baselines.keys() {
		baselines[path], _ = t.baselines.get(path)
	}
	m.mu.Unlock()
	for path, version := range baselines {
		if meta, ok := metadata(path); ok && meta == version.meta {
			continue
		}
		m.mu.Lock()
		if current, ok := t.baselines.get(path); ok && current == version {
			t.baselines.del(path)
		}
		m.mu.Unlock()
	}
}

// invalidate clears dedup and missing-path entries for path. Caller must hold m.mu.
func (t *track) invalidate(path string) {
	for _, k := range t.dedup.keys() {
		if k.path == path {
			t.dedup.del(k)
		}
	}
	t.missing.del(missingKey{"read", path})
	t.missing.del(missingKey{"search", path})
}

// outdated invalidates dedup, baseline, and coverage state for externally modified paths or everything under folder.
func (m *memory) outdated(t *track, folder string, paths []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hit := func(path string) bool {
		if len(paths) == 0 {
			return fsx.Within(path, folder)
		}
		return slices.Contains(paths, path)
	}
	for _, k := range t.dedup.keys() {
		if hit(k.path) {
			t.dedup.del(k)
		}
	}
	for _, path := range t.baselines.keys() {
		if hit(path) {
			t.baselines.del(path)
		}
	}
	for _, path := range t.coverage.keys() {
		if hit(path) {
			t.coverage.del(path)
		}
	}
}

// invalidateEntry clears dedup and missing-path entries for path under m.mu.
func (m *memory) invalidateEntry(t *track, path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.invalidate(path)
}

// stamp invalidates caches for path and records its current version.
func (m *memory) stamp(t *track, path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.invalidate(path)
	if at, ok := versionOf(path); ok {
		t.stamps.set(path, at)
		t.trim()
	}
}

// drifted reports whether path on disk differs from the version last observed by this session.
func (m *memory) drifted(t *track, path string) bool {
	m.mu.Lock()
	seen, ok := t.stamps.get(path)
	m.mu.Unlock()
	if !ok {
		return false
	}
	current, exists := versionOf(path)
	return exists && current != seen
}

// markBaseline records a full-file baseline for path if its current SHA-256 matches expected.
func (m *memory) markBaseline(t *track, path, expected string) {
	v, ok := readVersion(path)
	if !ok || expected != "" && v.sha() != expected {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t.baselines.set(path, v)
	t.blind.del(path)
	t.trim()
}

// hasBaseline reports whether the session has an up-to-date full-file baseline for path.
func (m *memory) hasBaseline(t *track, path string) bool {
	m.mu.Lock()
	baseline, ok := t.baselines.get(path)
	m.mu.Unlock()
	if !ok {
		return false
	}
	v, ok := readVersion(path)
	return ok && v == baseline
}

// known returns current SHA-256 digests for paths matching the session baseline on disk.
func (m *memory) known(t *track, paths []string) map[string]string {
	m.mu.Lock()
	baselines := map[string]fileVersion{}
	for _, path := range t.baselines.keys() {
		baselines[path], _ = t.baselines.get(path)
	}
	m.mu.Unlock()
	out := map[string]string{}
	for _, path := range paths {
		baseline, ok := baselines[path]
		if path == "" || !ok {
			continue
		}
		if _, done := out[path]; done {
			continue
		}
		if v, ok := readVersion(path); ok && v == baseline {
			out[path] = baseline.sha()
		}
	}
	return out
}

// carry updates baselines across patch writes when pre-edit hashes match, marking unverified writes as blind.
func (m *memory) carry(t *track, known map[string]string, writes []patchWrite, resolved map[string]string) {
	lookup := map[string]string{}
	for raw, path := range resolved {
		if path != "" {
			lookup[raw], lookup[path] = path, path
		}
	}
	vouched := map[string]*string{}
	for path, sha := range known {
		vouched[path] = &sha
	}
	written := map[string]*string{}
	var order []string
	for _, w := range writes {
		path, ok := lookup[w.path]
		if !ok {
			continue
		}
		trusted := w.readKnown && (w.read == "" || vouched[path] != nil && *vouched[path] == w.read)
		if trusted && w.writtenKnown {
			sha := w.written
			vouched[path] = &sha
		} else {
			vouched[path] = nil
		}
		if _, seen := written[path]; !seen {
			order = append(order, path)
		}
		written[path] = nil
		if w.writtenKnown {
			sha := w.written
			written[path] = &sha
		}
	}
	for _, path := range order {
		sha := written[path]
		if sha == nil {
			continue
		}
		if vouched[path] != nil {
			m.markBaseline(t, path, *sha)
			continue
		}
		m.mu.Lock()
		t.blind.set(path, *sha)
		t.trim()
		m.mu.Unlock()
	}
}

// ownBlind reports whether path on disk matches the digest written by this session's blind patch.
func (m *memory) ownBlind(t *track, path string) bool {
	m.mu.Lock()
	sha, ok := t.blind.get(path)
	m.mu.Unlock()
	if !ok {
		return false
	}
	v, ok := readVersion(path)
	return ok && v.sha() == sha
}

// cover merges a read range [start, end] and reports whether the full file is covered without redaction. Caller must hold m.mu.
func (t *track) cover(path string, version fileVersion, start, end, total int, redacted bool) (bool, bool) {
	entry, ok := t.coverage.get(path)
	if !ok || entry.version != version || len(entry.ranges) > coverageCap {
		entry = &coverage{version: version}
		t.coverage.set(path, entry)
	}
	entry.redacted = entry.redacted || redacted
	ranges := append(slices.Clone(entry.ranges), [2]int{start, end})
	slices.SortFunc(ranges, func(a, b [2]int) int {
		if a[0] != b[0] {
			return a[0] - b[0]
		}
		return a[1] - b[1]
	})
	var merged [][2]int
	for _, r := range ranges {
		if n := len(merged); n > 0 && r[0] <= merged[n-1][1]+1 {
			merged[n-1][1] = max(merged[n-1][1], r[1])
			continue
		}
		merged = append(merged, r)
	}
	entry.ranges = merged
	return total > 0 && merged[0][0] <= 1 && merged[0][1] >= total, entry.redacted
}

// failed increments and returns the consecutive failed-patch count for path.
func (m *memory) failed(t *track, path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !t.failures.has(path) {
		t.failures.cap(failuresCap - 1)
	}
	n, _ := t.failures.get(path)
	t.failures.set(path, n+1)
	return n + 1
}

// succeeded clears failed-patch counters for paths.
func (m *memory) succeeded(t *track, paths []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, path := range paths {
		t.failures.del(path)
	}
}

// recordRead records a session read timestamp, version, and whether the view was partial.
func (m *memory) recordRead(t *track, path, version string, partial bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.reads.set(path, stamp{version, time.Now(), partial})
	t.reads.cap(readsCap)
}

// noteWrite records this session in the bounded writer history for path and updates its read stamp.
func (m *memory) noteWrite(t *track, path string) {
	if t == nil || path == "" {
		return
	}
	at, exists := versionOf(path)
	now := time.Now()
	profile := ""
	if t.cfg != nil {
		profile = t.cfg.Profile()
	}
	key := writerKey{profile: profile, path: path}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneWritersLocked(now)
	m.seq++
	list := slices.DeleteFunc(m.writers[key], func(w writer) bool { return w.session == t.session })
	list = append(list, writer{session: t.session, at: now, seq: m.seq})
	if len(list) > writersPerPath {
		list = slices.Clone(list[len(list)-writersPerPath:])
	}
	m.writers[key] = list
	if m.oldest.IsZero() || now.Before(m.oldest) {
		m.oldest = now
	}
	for len(m.writers) > writersCap {
		var oldest writerKey
		seq := ^uint64(0)
		for k, entries := range m.writers {
			if n := len(entries); n > 0 && entries[n-1].seq < seq {
				oldest, seq = k, entries[n-1].seq
			}
		}
		delete(m.writers, oldest)
	}
	if exists {
		t.reads.set(path, stamp{at, now, false})
		t.reads.cap(readsCap)
	} else {
		t.reads.del(path)
	}
}

// knownReads returns sorted paths read or written by the session across leased environments.
func (m *memory) knownReads(cfg *config.Config, session string) []string {
	if session == "" {
		session = "default"
	}
	profile := cfg.Profile()
	m.mu.Lock()
	defer m.mu.Unlock()
	var paths []string
	for key, t := range m.sessions {
		if key.profile == profile && key.session == session {
			paths = append(paths, t.reads.keys()...)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// writesSince returns paths in cfg's profile written since the given time by sessions other than exclude, grouped by session.
func (m *memory) writesSince(cfg *config.Config, exclude string, since time.Time, paths []string) map[string][]string {
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneWritersLocked(now)
	if paths == nil {
		for key := range m.writers {
			if key.profile == profile {
				paths = append(paths, key.path)
			}
		}
	}
	out := map[string][]string{}
	for _, path := range paths {
		for _, w := range m.writers[writerKey{profile: profile, path: path}] {
			if w.session != exclude && !w.at.Before(since) && !slices.Contains(out[w.session], path) {
				out[w.session] = append(out[w.session], path)
			}
		}
	}
	for session := range out {
		slices.Sort(out[session])
	}
	return out
}

// stale returns an error message if writing path would overwrite concurrent or external edits, or "" if safe.
func (m *memory) stale(t *track, path string) string {
	return m.staleCheck(t, path, true)
}

// staleEntry returns an error message if deleting or moving path would destroy concurrent sibling or external edits, or "" if safe.
func (m *memory) staleEntry(t *track, path string) string {
	return m.staleCheck(t, path, false)
}

func (m *memory) staleCheck(t *track, path string, fullRead bool) string {
	if t == nil || path == "" {
		return ""
	}
	profile := ""
	if t.cfg != nil {
		profile = t.cfg.Profile()
	}
	now := time.Now()
	m.mu.Lock()
	m.pruneWritersLocked(now)
	seen, read := t.reads.get(path)
	var last *writer
	for _, w := range m.writers[writerKey{profile: profile, path: path}] {
		if w.session != t.session {
			copied := w
			last = &copied
		}
	}
	m.mu.Unlock()
	if !read && last == nil {
		return ""
	}
	current, ok := versionOf(path)
	if !ok {
		return ""
	}
	if last != nil {
		if !read {
			return path + " was modified by sibling subagent '" + last.session + "' but this agent never read it. Read the file before writing to " +
				"avoid overwriting the sibling's changes."
		}
		if last.at.After(seen.at) {
			return path + " was modified by sibling subagent '" + last.session + "' at " + last.at.Format("15:04:05") + ", after this agent's last " +
				"read at " + seen.at.Format("15:04:05") + ". Re-read the file before writing."
		}
	}
	if read {
		if current != seen.version {
			return path + " was modified since you last read it on disk (external edit or unrecorded writer). Re-read the file before writing."
		}
		if fullRead && seen.partial {
			return path + " was last read with offset/limit pagination (partial view). Read the remaining pages, or use patch, before overwriting it."
		}
		return ""
	}
	return path + " was not read by this agent. Read the file first so you can write an informed edit."
}
