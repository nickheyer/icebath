package sessions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Backlog limits: the messages held in memory per session before the oldest spill to disk, and the consecutive failed appends after which
// a session's backlog moves to disk and the outage is reported as needing attention.
const (
	backlogHeld  = 200
	backlogStall = 3
)

// Suffixes of spool files taken out of the replay: a file that no longer parses, a row the store refuses on its own values, and a written
// row whose file could not be deleted.
const (
	spoolUnreadable = ".unreadable"
	spoolRejected   = ".rejected"
	spoolWritten    = ".written"
)

// Backlog holds transcript messages a store could not take because it was briefly unavailable, per session, and writes them in order
// before that session's next message once the store answers again. A session stalled past backlogStall failures, every message pushed
// out of the in-memory cap, and whatever is still held when the process stops move to spool files on disk, so a restart replays them
// instead of losing them. Messages the store refuses for good (a replaced or damaged file, a deleted session, a row it rejects on its own
// values) are set aside as JSON lines beside the spool, so nothing is lost while the cause is repaired.
type Backlog struct {
	// dir is the settings folder; spool files live under its set-aside folder.
	dir string
	mu  sync.Mutex
	// sessions holds the per-session queues, created on first use and dropped once drained.
	sessions map[string]*backlogged
	// reroutes maps a session closed by compression to the continuation its held rows moved to, so a later append naming the closed
	// session joins the continuation's queue behind them.
	reroutes map[string]string
	// seq orders spool files written within one process.
	seq uint64
}

// backlogged is one session's queue. writing serializes appends of the session so its rows keep their order.
type backlogged struct {
	writing  sync.Mutex
	pending  []*sessionsv1.Message
	failures int
	// spools lists the sessions whose spool files must be written before any newer row, oldest first: the queue's own session, and any
	// session closed by compression whose held rows moved to this queue.
	spools []string
	// users counts the appends holding or waiting on writing, so an idle drained queue can be dropped.
	users int
}

// ErrBacklogged reports that messages were kept in the backlog instead of written; they carry no row IDs yet and are written, in order,
// before the session's next message once the store answers again.
var ErrBacklogged = errors.New("The session database is unavailable, so these messages are held and will be saved once it answers again.")

// ErrSetAside reports that the store refused messages for good, so they were saved as a file in the set-aside folder of the settings
// folder instead. The caller must not write or divert them again.
var ErrSetAside = errors.New("The session database refused these messages, so they were saved to the set-aside folder instead.")

// NewBacklog returns a backlog spooling under the settings folder dir.
func NewBacklog(dir string) *Backlog {
	return &Backlog{dir: dir, sessions: map[string]*backlogged{}, reroutes: map[string]string{}}
}

// spoolDir is where stalled and overflowing messages wait on disk.
func (b *Backlog) spoolDir() string {
	return filepath.Join(b.dir, setAside, "pending")
}

// follow returns the session the rows of session go to: the end of its compression reroutes, cycle guarded. Caller must own mu.
func (b *Backlog) follow(session string) string {
	seen := map[string]bool{}
	for !seen[session] {
		next, moved := b.reroutes[session]
		if !moved {
			break
		}
		seen[session] = true
		session = next
	}
	return session
}

// take returns the queue the rows of session go to and its session, counting the caller as a user until release.
func (b *Backlog) take(session string) (string, *backlogged) {
	b.mu.Lock()
	defer b.mu.Unlock()
	session = b.follow(session)
	return session, b.queue(session)
}

// queue returns session's queue, creating it, and counts the caller as a user. Caller must own mu.
func (b *Backlog) queue(session string) *backlogged {
	q := b.sessions[session]
	if q == nil {
		q = &backlogged{}
		b.sessions[session] = q
	}
	q.users++
	return q
}

// release drops the caller's use of session's queue and forgets the queue once it is idle and drained.
func (b *Backlog) release(session string, q *backlogged) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if q.users--; q.users == 0 && len(q.pending) == 0 && len(q.spools) == 0 && b.sessions[session] == q {
		delete(b.sessions, session)
	}
}

// moved reports whether session was rerouted to a continuation since the caller took its queue.
func (b *Backlog) moved(session string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, rerouted := b.reroutes[session]
	return rerouted
}

// Append writes messages to session after any backlog the session holds and returns the session written to. When the store is briefly
// unavailable, or its file cannot be opened, the messages join the backlog and Append returns ErrBacklogged. When the session was closed
// by compression, its backlog and the messages follow it to its live continuation, later appends naming it follow too, and the
// continuation is returned. Messages the store refuses for good are set aside and reported with ErrSetAside, joined with the store's
// error; a row refused on its own values is set aside alone and the rows after it are still written.
func (b *Backlog) Append(ctx context.Context, store Store, session string, messages ...*sessionsv1.Message) (string, error) {
	var refused []error
	given := messages
	for {
		target, q := b.take(session)
		q.writing.Lock()
		if b.moved(target) {
			// Compression moved this queue on while the caller waited for it.
			q.writing.Unlock()
			b.release(target, q)
			continue
		}
		q.pending = append(q.pending, messages...)
		messages = nil
		b.overflow(target, q)
		next, err := b.drain(ctx, store, target, q, &refused)
		if errors.Is(err, ErrBacklogged) {
			detach(q, given)
		}
		if next != "" {
			b.reroute(target, next, q)
		}
		q.writing.Unlock()
		b.release(target, q)
		if next != "" {
			session = next
			continue
		}
		if err == nil && len(refused) > 0 {
			err = fmt.Errorf("%w %w", ErrSetAside, errors.Join(refused...))
		}
		return target, err
	}
}

// detach replaces the caller's messages still held in q with copies. The caller goes on to show and keep its messages, and the write
// that finally saves a held row stamps its row ID, time and UID on it, possibly from another goroutine, so that write must never touch a
// message the caller shared. Caller must own q.writing.
func detach(q *backlogged, given []*sessionsv1.Message) {
	for i, m := range q.pending {
		if slices.Contains(given, m) {
			q.pending[i] = proto.CloneOf(m)
		}
	}
}

// drain writes q's spool files and pending messages to target in order until both are empty, the store fails, or target turns out to be
// closed by compression with a live continuation, which it returns for the caller to move the queue to. Caller must own q.writing.
func (b *Backlog) drain(ctx context.Context, store Store, target string, q *backlogged, refused *[]error) (string, error) {
	for len(q.pending) > 0 || len(q.spools) > 0 {
		err := b.drainSpool(ctx, store, target, q)
		if err == nil && len(q.pending) > 0 {
			err = store.Append(ctx, target, q.pending[0])
			if rejected(err) {
				// No retry can write a row the store refuses on its own values, so it must not hold back the rows after it.
				log.Error().Str("session", target).Err(err).Msg("Transcript row refused on its own values; setting it aside")
				b.setAside(target, q.pending[:1])
				q.pending = q.pending[1:]
				*refused = append(*refused, err)
				continue
			}
			if err == nil {
				q.pending = q.pending[1:]
			}
		}
		if err == nil {
			q.failures = 0
			continue
		}
		if closed, ok := errors.AsType[*fault.CompressionClosed](err); ok {
			if next := b.continuation(ctx, store, target, closed); next != "" {
				return next, nil
			}
			// No live continuation takes the rows: holding them would block every later write of the session.
			log.Error().Str("session", target).Int("held", len(q.pending)).Msg("Transcript rows refused because the session was " +
				"closed by compression and has no live continuation; setting them aside")
			return "", b.refuse(target, q, err)
		}
		if retried(err) {
			return "", b.hold(target, q, err)
		}
		log.Error().Str("session", target).Int("held", len(q.pending)).Err(err).Msg("Transcript rows refused for good; setting them aside")
		return "", b.refuse(target, q, err)
	}
	return "", nil
}

// hold counts a failed attempt to write q's backlog, moving the backlog to disk once the session stalled, and returns ErrBacklogged with
// the cause. Caller must own q.writing.
func (b *Backlog) hold(target string, q *backlogged, err error) error {
	q.failures++
	if q.failures >= backlogStall {
		spooled := b.spoolAll(target, q)
		log.Error().Str("session", target).Int("failures", q.failures).Int("pending", len(q.pending)).Int("spooled", spooled).Err(err).
			Msg("Transcript append keeps failing; the session's backlog moved to disk and needs attention")
	} else {
		log.Warn().Str("session", target).Int("failures", q.failures).Int("pending", len(q.pending)).Err(err).
			Msg("Transcript append failed; keeping the messages to retry before the next one")
	}
	return fmt.Errorf("%w %s", ErrBacklogged, strings.TrimSpace(err.Error()))
}

// refuse sets q's pending messages aside, empties the queue, and returns ErrSetAside joined with the store's error, keeping ErrHalted and
// the store's kinds in the chain. Caller must own q.writing.
func (b *Backlog) refuse(target string, q *backlogged, err error) error {
	held := len(q.pending)
	b.setAside(target, q.pending)
	q.pending, q.failures = nil, 0
	if held == 0 {
		return err
	}
	return fmt.Errorf("%w %w", ErrSetAside, err)
}

// reroute moves q, the queue of session, onto the queue of its live continuation next and records the reroute, so the closed session's
// spool files and held rows are written before anything queued for next. Caller must own q.writing; next's lock is taken after it, which
// cannot deadlock because a continuation never reroutes to its own ancestor.
func (b *Backlog) reroute(session, next string, q *backlogged) {
	b.mu.Lock()
	b.reroutes[session] = next
	cq := b.queue(next)
	b.mu.Unlock()
	cq.writing.Lock()
	if len(cq.spools) > 0 && len(q.pending) > 0 {
		// Rows queued for next on disk are newer than the closed session's held rows, so the held rows go to disk ahead of them.
		b.spoolAll(session, q)
	}
	cq.pending = append(q.pending, cq.pending...)
	spools := slices.Clone(q.spools)
	for _, owner := range cq.spools {
		if !slices.Contains(spools, owner) {
			spools = append(spools, owner)
		}
	}
	cq.spools = spools
	cq.failures = max(cq.failures, q.failures)
	q.pending, q.spools, q.failures = nil, nil, 0
	cq.writing.Unlock()
	b.release(next, cq)
	log.Info().Str("session", session).Str("continuation", next).Msg("Transcript rows follow the session's compression continuation")
}

// rejected reports whether err is the store refusing a row on its own values, which no retry can change.
func rejected(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == fault.ReasonInvalidParams
}

// retried reports whether err is an outage a later attempt can get past: contention, a transient failure, a store that cannot be reached
// or opened, or an attempt that ran out of time.
func retried(err error) bool {
	return errors.Is(err, fault.ErrTransient) || errors.Is(err, fault.ErrUnavailable) || errors.Is(err, ErrUnopened) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// continuation returns the live compression continuation of target named by closed, or "" when there is none to follow.
func (b *Backlog) continuation(ctx context.Context, store Store, target string, closed *fault.CompressionClosed) string {
	tip := closed.Tip
	if tip == "" || tip == target {
		found, err := store.Tip(ctx, target)
		if err != nil {
			return ""
		}
		tip = found
	}
	if tip == "" || tip == target {
		return ""
	}
	if row, err := store.Get(ctx, tip); err != nil || row.GetEnded() != nil {
		return ""
	}
	return tip
}

// overflow moves the oldest pending messages of session past backlogHeld to disk, or drops them with a warning when the spool fails.
// Caller must own q.writing.
func (b *Backlog) overflow(session string, q *backlogged) {
	for len(q.pending) > backlogHeld {
		if err := b.spool(session, q.pending[0]); err != nil {
			log.Warn().Str("session", session).Err(err).Msg("Transcript backlog is full and its oldest message could not be spooled; dropping it")
		} else {
			q.spooledBy(session)
		}
		q.pending = q.pending[1:]
	}
}

// spooledBy records that session has spool files q must write before its pending messages.
func (q *backlogged) spooledBy(session string) {
	if !slices.Contains(q.spools, session) {
		q.spools = append(q.spools, session)
	}
}

// spoolAll moves q's whole in-memory backlog to disk under session, oldest first, stopping at the first failure so order holds. Caller
// must own q.writing.
func (b *Backlog) spoolAll(session string, q *backlogged) int {
	moved := 0
	for _, message := range q.pending {
		if b.spool(session, message) != nil {
			break
		}
		moved++
	}
	if moved > 0 {
		q.spooledBy(session)
		q.pending = slices.Delete(q.pending, 0, moved)
	}
	return moved
}

// spool writes one message of session to its own file, named so files sort in the order they were written.
func (b *Backlog) spool(session string, message *sessionsv1.Message) error {
	name, ok := Filename{Before: "pending-", After: ""}.For(session)
	if !ok {
		return errors.New("This session ID would place its spool file outside the spool folder.")
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(message)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.seq++
	seq := b.seq
	b.mu.Unlock()
	if err := os.MkdirAll(b.spoolDir(), 0o700); err != nil {
		return err
	}
	file := filepath.Join(b.spoolDir(), fmt.Sprintf("%s.%020d.%06d.json", name, time.Now().UnixNano(), seq))
	return fsx.Replace(file, data, 0o600)
}

// spoolFile is one spool file and the session that wrote it.
type spoolFile struct {
	path, session string
	// at and seq order files: the write time in nanoseconds and the process sequence number.
	at, seq int64
}

// spoolFiles lists session's spool files in the order they were written.
func (b *Backlog) spoolFiles(session string) []string {
	name, ok := Filename{Before: "pending-", After: ""}.For(session)
	if !ok {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(b.spoolDir(), name+".*.json"))
	slices.Sort(files)
	return files
}

// allSpools lists every spool file in the spool folder, parsed, oldest first.
func (b *Backlog) allSpools() ([]spoolFile, error) {
	files, err := filepath.Glob(filepath.Join(b.spoolDir(), "pending-*.json"))
	if err != nil {
		return nil, err
	}
	var out []spoolFile
	for _, path := range files {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "pending-"), ".json"), ".")
		if len(parts) < 3 {
			continue
		}
		at, atErr := strconv.ParseInt(parts[len(parts)-2], 10, 64)
		seq, seqErr := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		session := strings.Join(parts[:len(parts)-2], ".")
		if atErr != nil || seqErr != nil || session == "" {
			continue
		}
		out = append(out, spoolFile{path: path, session: session, at: at, seq: seq})
	}
	slices.SortFunc(out, func(a, b spoolFile) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.seq, b.seq), strings.Compare(a.path, b.path))
	})
	return out, nil
}

// drainSpool writes the spool files of q's spool sessions to target in order, deleting each once written. It stops at the first failure
// and returns it, keeping that file and the ones after it for the next attempt. A file that no longer parses, or whose row the store
// refuses on its own values, is taken out of the replay so it cannot block the session. Caller must own q.writing.
func (b *Backlog) drainSpool(ctx context.Context, store Store, target string, q *backlogged) error {
	for len(q.spools) > 0 {
		owner := q.spools[0]
		for _, file := range b.spoolFiles(owner) {
			data, err := os.ReadFile(file)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			message := &sessionsv1.Message{}
			if err := protojson.Unmarshal(data, message); err != nil {
				log.Warn().Str("file", file).Err(err).Msg("Transcript spool file no longer parses; setting it aside")
				_ = os.Rename(file, file+spoolUnreadable)
				continue
			}
			if err := store.Append(ctx, target, message); err != nil {
				if rejected(err) {
					log.Error().Str("file", file).Err(err).Msg("Spooled transcript row refused on its own values; setting it aside")
					_ = os.Rename(file, file+spoolRejected)
					continue
				}
				if errors.Is(err, ErrNotFound) {
					// The session was deleted while its rows waited: nothing can take them any more, so they join the set-aside file.
					b.setAsideSpools(target, owner)
					q.spools = q.spools[1:]
				}
				return err
			}
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				// A file that cannot be deleted would be written twice; take it out of the replay instead.
				_ = os.Rename(file, file+spoolWritten)
			}
		}
		q.spools = q.spools[1:]
	}
	return nil
}

// setAsideSpools moves the spool files of owner into the set-aside file of target, deleting each once saved there.
func (b *Backlog) setAsideSpools(target, owner string) {
	for _, file := range b.spoolFiles(owner) {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		message := &sessionsv1.Message{}
		if protojson.Unmarshal(data, message) != nil {
			_ = os.Rename(file, file+spoolUnreadable)
			continue
		}
		if _, err := Divert(b.dir, target, message); err != nil {
			log.Error().Str("file", file).Err(err).Msg("Spooled transcript row could not be set aside; keeping its spool file")
			continue
		}
		_ = os.Remove(file)
	}
}

// setAside saves messages a store refused for good as JSON lines beside the spool, so nothing is lost while the file is repaired.
func (b *Backlog) setAside(session string, messages []*sessionsv1.Message) {
	if len(messages) == 0 {
		return
	}
	copied := make([]*sessionsv1.Message, len(messages))
	for i, message := range messages {
		copied[i] = proto.Clone(message).(*sessionsv1.Message)
	}
	if path, err := Divert(b.dir, session, copied...); err != nil {
		log.Error().Str("session", session).Err(err).Msg("Transcript backlog could not be set aside")
	} else if path != "" {
		log.Warn().Str("session", session).Str("path", path).Int("messages", len(copied)).Msg("Transcript backlog set aside")
	}
}

// Recover writes every spool file left by an earlier process before turns resume, so a row written later can never land ahead of the
// backlog. Files are grouped by the live compression continuation of their session and written oldest first, so the rows of a closed
// session land before those of its continuation. Every session with files is marked first, also when store is nil because it cannot be
// opened yet, so its next append drains its files before anything newer. It returns how many messages were written.
func (b *Backlog) Recover(ctx context.Context, store Store) (int, error) {
	files, err := b.allSpools()
	if err != nil || len(files) == 0 {
		return 0, err
	}
	// Group the sessions by the session their rows go to, oldest file first.
	var order []string
	owners := map[string][]string{}
	for _, file := range files {
		target := file.session
		if store != nil {
			target = cmp.Or(b.tipOf(ctx, store, file.session), file.session)
		}
		if _, known := owners[target]; !known {
			order = append(order, target)
		}
		if !slices.Contains(owners[target], file.session) {
			owners[target] = append(owners[target], file.session)
		}
	}
	b.mu.Lock()
	for target, sessions := range owners {
		for _, session := range sessions {
			if session != target {
				b.reroutes[session] = target
			}
		}
		q := b.sessions[target]
		if q == nil {
			q = &backlogged{}
			b.sessions[target] = q
		}
		for _, session := range sessions {
			q.spooledBy(session)
		}
	}
	b.mu.Unlock()
	if store == nil {
		return 0, nil
	}
	written := 0
	for _, target := range order {
		_, q := b.take(target)
		q.writing.Lock()
		before := b.spooledCount(q)
		err := b.drainSpool(ctx, store, target, q)
		written += before - b.spooledCount(q)
		q.writing.Unlock()
		b.release(target, q)
		if err != nil {
			log.Warn().Str("session", target).Err(err).Msg("Transcript spool replay failed; the session drains it before its next message")
		}
	}
	return written, nil
}

// spooledCount counts the spool files of q's spool sessions. Caller must own q.writing.
func (b *Backlog) spooledCount(q *backlogged) int {
	n := 0
	for _, owner := range q.spools {
		n += len(b.spoolFiles(owner))
	}
	return n
}

// tipOf returns the live compression continuation of session, or "" when it is its own tip or cannot be read.
func (b *Backlog) tipOf(ctx context.Context, store Store, session string) string {
	tip, err := store.Tip(ctx, session)
	if err != nil {
		return ""
	}
	return tip
}

// Forget drops session's in-memory backlog, for a rewrite, rewind, or refused-turn retention that replaces the transcript the backlog
// would have extended. Spool files stay on disk and are written before the session's next message.
func (b *Backlog) Forget(session string) {
	target, q := b.take(session)
	q.writing.Lock()
	q.pending, q.failures = nil, 0
	q.writing.Unlock()
	b.release(target, q)
}

// Spill moves every message still held in memory to spool files, for a stopping process, so the next start writes them before anything
// newer instead of losing them. Messages whose spool write fails are set aside. A nil backlog holds nothing.
func (b *Backlog) Spill() {
	if b == nil {
		return
	}
	b.mu.Lock()
	held := make(map[string]*backlogged, len(b.sessions))
	for session, q := range b.sessions {
		q.users++
		held[session] = q
	}
	b.mu.Unlock()
	for session, q := range held {
		q.writing.Lock()
		if spooled := b.spoolAll(session, q); spooled > 0 {
			log.Info().Str("session", session).Int("messages", spooled).Msg("Held transcript rows spooled to disk at stop")
		}
		if len(q.pending) > 0 {
			b.setAside(session, q.pending)
			q.pending = nil
		}
		q.writing.Unlock()
		b.release(session, q)
	}
}
