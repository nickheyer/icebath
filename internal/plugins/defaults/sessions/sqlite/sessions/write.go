package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum wait for another process's transaction, checkpoint, or VACUUM before failing a write.
	writePatience = 20 * time.Second
	// Transcript writes wait longer to avoid losing model output.
	transcriptPatience = 60 * time.Second
	// Per-attempt SQLite busy_timeout before yielding to Go-side jittered retries across processes.
	writerBusy = time.Second
	// Per-statement lock wait outside retry loops (open, maintenance, and read queries).
	connBusy = 5 * time.Second
	// Maximum wait for an active remote compression lock on a session before returning refusal.
	compressionWait = 5 * time.Second
	// Completed writes between passive WAL checkpoints and bounded search index merges.
	checkpointEvery = 50
	mergeEvery      = 1000
)

const corruptText = "Session database is damaged beyond its search index, so icebath disabled writes to it. Repair it with /storage repair or " +
	"run /storage rescue on %s. SQLite: %s."

const lockedText = "Session database is busy because another icebath process has locked it for more than %s, such as during a long " +
	"cleanup. The database is intact, so try again when the other process finishes."

// Actionable user-facing error templates for SQLite file errors.
const (
	readOnlyText = "Cannot write to the session database at %s because the file or parent directory is read-only for your user. Make " +
		"them writable with chmod u+rw and try again."
	diskText     = "The disk containing the session database at %s reported an I/O error, so icebath could not save. Check the disk and try again."
	fullText     = "The disk containing the session database is full, so icebath cannot save. Free space in %s and try again."
	cantOpenText = "Cannot open the session database at %s. Verify that directory %s exists and is writable by your user."
	failedText   = "Cannot open session database at %s (SQLite: %s). Run /storage repair to check and fix it."
)

// errWriterBusy indicates timeout waiting for the process-local writer connection while another local write, maintenance run,
// or checkpoint occupied it. Preserving the SQLite "database is locked" prefix ensures contention classifiers treat it uniformly.
var errWriterBusy = errors.New("database is locked (in-process writer connection stayed busy past write patience)")

// probes reads file headers using long-lived open descriptors so closing temporary descriptors never drops POSIX SQLite locks.
var probes sqlitex.Prober

// said strips any trailing numeric SQLite result code suffix from err.Error().
func said(err error) string {
	text := err.Error()
	if open := strings.LastIndex(text, " ("); open > 0 && strings.HasSuffix(text, ")") {
		if _, err := strconv.Atoi(text[open+2 : len(text)-1]); err == nil {
			return text[:open]
		}
	}
	return text
}

// health returns any fatal write-halting error: prior damage recorded in-process, stored halt state,
// or on-disk file replacement detected by haltIfChanged.
func (s *store) health() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Refuse writes on any path already marked damaged by another handle in this process.
	if err := damaged(s.path); err != nil {
		s.halted = err
		return err
	}
	if s.halted != nil {
		return s.halted
	}
	return s.haltIfChanged()
}

// swapped reports whether the path on disk was deleted, replaced (different dev/ino), or overwritten in place
// (different application ID). Requires s.mu. Missing filesystem IDs or uncheckpointed WAL headers do not trigger false positives.
func (s *store) swapped() bool {
	if s.dev != 0 || s.ino != 0 {
		info, err := os.Stat(s.path)
		if err != nil {
			return true
		}
		if dev, ino := identity(s.path, info); dev != s.dev || ino != s.ino {
			return true
		}
	}
	if s.application == 0 {
		return false
	}
	disk, ok := probes.ApplicationID(s.path)
	return ok && disk != 0 && disk != s.application
}

// write executes fn inside an immediate write transaction using the default writePatience.
func (s *store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.writeWithin(ctx, writePatience, fn)
}

// writeWithin executes fn inside a write transaction within patience, retrying contention with jitter and waiting up to
// compressionWait on active remote compression locks. Transient I/O errors before fn begins retry once. Search index
// corruption detaches the broken index and retries, while other structural corruption halts further writes to the file.
func (s *store) writeWithin(ctx context.Context, patience time.Duration, fn func(tx *sql.Tx) error) error {
	// Refresh profile ownership in the registry after releasing locks if ownership checks failed during the transaction.
	defer func() {
		if s.lost.Swap(false) {
			s.registry.Owning()
		}
	}()
	// Reject writes while owning a memory lock that blocks other sessions.
	if err := memlock.Check("write"); err != nil {
		return err
	}
	s.follow(ctx)
	s.gate.RLock()
	defer s.gate.RUnlock()
	here := writeSite(fn)
	// Attribute trigger rows in the changes table to this writer process.
	setWriter(s.self())
	// Ensure our lock file exists so peer processes can inspect lock holders.
	s.registry.Self().Mend()
	db, err := s.openFor(ctx, "write")
	if err != nil {
		return err
	}
	start := time.Now()
	ioRetried := false
	// Timestamp and remaining budget for waiting out an active compression lock.
	var summarized time.Time
	var summaryWait time.Duration
	for {
		if err := s.health(); err != nil {
			return err
		}
		left := max(patience-time.Since(start), 0)
		started, err := s.attempt(ctx, db, here, left, min(left, writerBusy), fn)
		if err == nil {
			s.committed(ctx, db)
			return nil
		}
		if errors.Is(err, errWriterBusy) {
			return s.heldHere(db, here, patience, err)
		}
		if errors.Is(err, fault.ErrCompressionInProgress) {
			// Compression locks guard consistency boundaries, so wait briefly for compression to finish before returning refusal.
			if summarized.IsZero() {
				summarized, summaryWait = time.Now(), min(compressionWait, max(patience-time.Since(start), 0))
			}
			if waited := time.Since(summarized); waited < summaryWait {
				if err := pause(ctx, waited, summaryWait); err != nil {
					return err
				}
				continue
			}
			return err
		}
		c, ok := code(err)
		if !ok && !noMoreRows(err) {
			return err
		}
		elapsed := time.Since(start)
		switch {
		case locked(err) || noMoreRows(err):
			if elapsed < patience {
				if err := pause(ctx, elapsed, patience); err != nil {
					return err
				}
				continue
			}
			return contended(s.path, here, patience, func() string { return describeHolders(lockHolders(s.path)) }, err)
		case c&0xff == codeIOErr && !started && !ioRetried && elapsed < patience:
			// Transaction never started, so fn has not run and retrying once is safe.
			ioRetried = true
			if err := pause(ctx, elapsed, patience); err != nil {
				return err
			}
			continue
		case indexScoped(err) || schemaMalformed(err) || structural(err):
			// Treat replaced files as non-recoverable here rather than repairing over a new file.
			if halt := s.health(); halt != nil {
				return halt
			}
			if indexScoped(err) {
				if s.detach(ctx, err) == nil {
					continue
				}
				return translate(s.path, err)
			}
			if schemaMalformed(err) {
				return translate(s.path, err)
			}
			s.mu.Lock()
			if s.halted == nil {
				s.halted = quarantined(s.path, err)
			}
			halted := s.halted
			s.mu.Unlock()
			return halted
		}
		return translate(s.path, err)
	}
}

// attempt executes one transaction attempt on the writer connection and returns whether fn ran.
// Waits up to wait for the local writer connection and busy for SQLite file locks.
func (s *store) attempt(ctx context.Context, db *sql.DB, here site, wait, busy time.Duration, fn func(tx *sql.Tx) error) (bool, error) {
	waiting, cancel := context.WithTimeout(ctx, max(wait, time.Millisecond))
	conn, err := db.Conn(waiting)
	cancel()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return false, errWriterBusy
		}
		return false, err
	}
	defer conn.Close()
	// Track active local occupant until connection returns so concurrent waiters can report who owns it.
	defer occupy(db, here)()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(max(busy, time.Millisecond).Milliseconds(), 10)); err != nil {
		return false, err
	}
	// Restoring the default connection busy_timeout before returning the connection to the pool.
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout = "+strconv.FormatInt(connBusy.Milliseconds(), 10))
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	release := hold(s.path, here)
	defer release()
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return true, err
	}
	if err := tx.Commit(); err != nil {
		// Failing Commit leaves an uncommitted transaction open on the pooled connection, so roll it back explicitly.
		conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return true, err
	}
	return true, nil
}

// once executes a single non-retried write transaction on the writer connection (used by open, maintenance, and index detach).
func (s *store) once(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	_, err := s.attempt(ctx, db, writeSite(fn), writePatience, connBusy, fn)
	return err
}

// heldHere formats a local writer contention error, naming the active local write if known or throttling a warning log when
// background maintenance or checkpointing occupied the connection.
func (s *store) heldHere(db *sql.DB, here site, patience time.Duration, err error) error {
	if held, ok := occupantOf(db); ok {
		return heldInProcess(s.path, here, held, patience, err)
	}
	if ownerDue(s.path, time.Now()) {
		log.Warn().Str("path", s.path).Str("waiter", here.String()).Dur("patience", patience).Msg("Session database write timed out waiting " +
			"for the in-process writer connection occupied by maintenance, checkpointing, or search index merge rather than another process. " +
			"Rate-limited to once per " + strs.Span(ownerLogEvery))
	}
	return fault.Contention(fmt.Sprintf(heldHereText, strs.Span(patience)), err)
}

// pause sleeps for a jittered retry backoff (short initially, longer after 2s) clamped to patience.
func pause(ctx context.Context, elapsed, patience time.Duration) error {
	low, high := 20, 150
	if elapsed >= 2*time.Second {
		low, high = 250, 1000
	}
	wait := min(time.Duration(low+mathrand.IntN(high-low))*time.Millisecond, max(patience-elapsed, time.Millisecond))
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// committed runs periodic post-write maintenance: passive WAL checkpoints, expired change cleanup, and bounded index merges.
func (s *store) committed(ctx context.Context, db *sql.DB) {
	n := s.writes.Add(1)
	if n%checkpointEvery == 0 {
		s.checkpoint(ctx, db)
		if _, err := db.ExecContext(ctx, `DELETE FROM changes WHERE at < ?`, now()-changesKept.Seconds()); err != nil {
			log.Debug().Err(err).Msg("Failed to prune old entries from changes table")
		}
	}
	if n%mergeEvery == 0 && !s.stale.Load() {
		// Ignore merge failures since the write transaction has already committed.
		if _, err := mergeIndexes(ctx, db, mergePages, mergeCommands); err != nil {
			log.Warn().Err(err).Msg("Post-write search index merge failed")
		}
	}
}

// checkpoint performs a non-blocking passive WAL checkpoint after pinning open file descriptors via sqlitex.Hold.
// Halted stores skip checkpointing to avoid writing WAL pages into a damaged or replaced database file.
func (s *store) checkpoint(ctx context.Context, db *sql.DB) {
	s.mu.Lock()
	skip := s.halted != nil || s.mode != sqliteconfig.WAL
	path, guard := s.path, s.guard
	s.mu.Unlock()
	if skip {
		return
	}
	held, err := sqlitex.Hold(fsx.Resolved(path), guard)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Missing lock coverage on session database WAL")
	}
	s.mu.Lock()
	s.guard = held
	s.mu.Unlock()
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Warn().Err(err).Msg("WAL checkpoint (PASSIVE) failed")
	}
}

// indexes returns active search index table names for this store.
func (s *store) indexes() []string {
	out := []string{wordIndex.table}
	if s.trigram.Load() {
		out = append(out, trigramIndex.table)
	}
	if s.bigram.Load() {
		out = append(out, bigramIndex.table)
	}
	return out
}

// read acquires a read handle and gate lock until done is called. Reads never block on writes and still succeed
// when writes are halted. Inside OneRead under WAL, returns the pinned read transaction handle instead.
func (s *store) read(ctx context.Context) (*sql.DB, func(), error) {
	// Reject reads while owning a memory lock that blocks other sessions.
	if err := memlock.Check("read"); err != nil {
		return nil, nil, err
	}
	// Inside OneRead, reuse the pinned read transaction without taking another reader permit or gate lock.
	if pinned := s.pinned(ctx); pinned != nil {
		return pinned, func() {}, nil
	}
	s.follow(ctx)
	s.gate.RLock()
	if _, err := s.openFor(ctx, "read"); err != nil {
		s.gate.RUnlock()
		return nil, nil, err
	}
	s.mu.Lock()
	reader, path := s.reader, s.path
	s.mu.Unlock()
	end, err := budgetOf(path).borrow(ctx, reader)
	if err != nil {
		s.gate.RUnlock()
		return nil, nil, translate(path, err)
	}
	return reader, func() {
		end()
		s.gate.RUnlock()
	}, nil
}

// writing acquires the writer connection and gate lock for out-of-band maintenance (FTS merges, checkpoints, VACUUM).
// Refuses halted stores so maintenance never mutates a damaged or replaced file in place.
func (s *store) writing(ctx context.Context) (*sql.DB, func(), error) {
	if err := memlock.Check("write"); err != nil {
		return nil, nil, err
	}
	s.follow(ctx)
	s.gate.RLock()
	db, err := s.openFor(ctx, "maintenance")
	if err == nil {
		err = s.health()
	}
	if err != nil {
		s.gate.RUnlock()
		return nil, nil, err
	}
	return db, s.gate.RUnlock, nil
}

// openPath ensures the database is open, enrolls it in the file read budget, and returns its path.
func (s *store) openPath(ctx context.Context) (string, error) {
	if err := memlock.Check("read"); err != nil {
		return "", err
	}
	s.follow(ctx)
	s.gate.RLock()
	defer s.gate.RUnlock()
	if _, err := s.openFor(ctx, "search"); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path, nil
}

// openFor returns the writer connection, opening the store if needed. If the store was closed while an in-process
// caller was still active (reopenNotice), logs a warning once. Deliberate reopens (LetGo, follow) skip this notice.
func (s *store) openFor(ctx context.Context, use string) (*sql.DB, error) {
	s.mu.Lock()
	reopening := s.reopenNotice && s.db == nil
	s.mu.Unlock()
	db, err := s.open(ctx)
	if err != nil || !reopening {
		return db, err
	}
	s.mu.Lock()
	due, path := s.reopenNotice, s.path
	s.reopenNotice = false
	s.mu.Unlock()
	if due {
		log.Warn().Str("path", path).Str("use", use).Msg("Session database was closed while an in-process " + use +
			" was still in flight, so the store reopened it")
	}
	return db, nil
}
