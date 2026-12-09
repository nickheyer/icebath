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

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// How long a write waits out another process's transaction, a checkpoint or a VACUUM before it gives up
	writePatience = 20 * time.Second
	// Transcript writes wait longer, since losing one loses what the model said
	transcriptPatience = 60 * time.Second
	// How long SQLite waits for another process's lock in one try of a write before the write pauses and tries again. It is short, so
	// writers of many processes take turns by their jitter instead of queueing inside SQLite
	writerBusy = time.Second
	// How long a statement waits for another process's lock outside a try of a write: at open, in maintenance, and on the readers
	connBusy = 5 * time.Second
	// How long a write waits out another process's live summary lock on its session, within its own patience. A summary is saved within
	// seconds, and the lock keeps a write of an older turn out of a summary that runs long, so the wait stays short
	compressionWait = 5 * time.Second
	// Writes between passive checkpoints, and between bounded search index merges
	checkpointEvery = 50
	mergeEvery      = 1000
)

const corruptText = "The session database is damaged beyond its search index, so icebath saves nothing more to it. Repair it in /storage, or " +
	"see what can be rescued from %s with Rescue there. SQLite said: %s."

const lockedText = "The session database is busy, because another icebath has held it for more than %s, such as for a long cleanup. The " +
	"database itself is fine, so try again once the other is done."

// Messages for the errors SQLite reports about the file, written so the user can act on them
const (
	readOnlyText = "icebath can't write to the session database at %s, because the file or its folder is read-only for your user. Make " +
		"them writable with chmod u+rw, then try again."
	diskText     = "The disk that holds the session database at %s reported an error, so icebath could not save. Check the disk, then try again."
	fullText     = "The disk that holds the session database is full, so icebath can't save to it. Free some space in %s, then try again."
	cantOpenText = "icebath can't open the session database at %s. Check that the folder %s exists and that your user can write to it."
	failedText   = "icebath can't use the session database at %s, because SQLite said: %s. Check and mend it with Repair in /storage."
)

// errWriterBusy is a wait for the writer connection of this process that ran out of patience, because another write of this process, or
// the maintenance or the checkpoint after one, held the connection the whole time. SQLite had no part in it, so the text is the one SQLite
// gives for a busy database, which every reader of an error takes for contention
var errWriterBusy = errors.New("database is locked (the writer connection of this icebath stayed busy past the write patience)")

// probes reads the headers of the database files that the stores of this process have open, through descriptors it keeps open, so a read
// never drops the locks SQLite holds on a file. There is one for the process, as the descriptors and the locks belong to the process
var probes sqlitex.Prober

// said returns the SQLite error text without the result code number at its end
func said(err error) string {
	text := err.Error()
	if open := strings.LastIndex(text, " ("); open > 0 && strings.HasSuffix(text, ")") {
		if _, err := strconv.Atoi(text[open+2 : len(text)-1]); err == nil {
			return text[:open]
		}
	}
	return text
}

// health returns the error that stops writes: another opener of this process found the file damaged, the store found it damaged,
// replaced or its write-ahead log lost earlier, or the file at the path is no longer the generation the store opened, which haltIfChanged
// tells
func (s *store) health() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A file that another opener of this process found damaged refuses writes through this handle too
	if err := damaged(s.path); err != nil {
		s.halted = err
		return err
	}
	if s.halted != nil {
		return s.halted
	}
	return s.haltIfChanged()
}

// swapped reports whether the file at the path is no longer the one the store opened: the file is gone, its device or inode differs, or its
// header carries another application id, as a copy written over the file in place does. An identity the file system did not report, and a
// header whose id the write-ahead log has yet to bring into the file, tell nothing. The caller holds mu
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

// write runs fn in one transaction that holds the write lock from its start, and retries with jitter while another process holds the lock
func (s *store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.writeWithin(ctx, writePatience, fn)
}

// writeWithin runs fn in one transaction on the writer connection that holds the write lock from its start, and commits it. The whole
// write waits at most patience: for the writer connection while another write of this process has it, and for the lock while another
// process has it, trying again after a jittered pause. fn runs again on each try, so it must leave nothing behind when its transaction
// rolls back. When fn meets another process's live summary lock on the session, the write tries again for up to compressionWait from
// that first refusal, never past the patience, and then gives the refusal back. A disk error before fn ran is tried once more, and one
// after fn ran is not, because the write may have landed. Damage to a search index detaches the indexes and the write goes on, and other
// damage stops every later write to the file
func (s *store) writeWithin(ctx context.Context, patience time.Duration, fn func(tx *sql.Tx) error) error {
	// When check finds that another process took over a session this process ran, this process finds its sessions' profiles again. The
	// registry hears about it after the transaction ends and the store releases its locks
	defer func() {
		if s.lost.Swap(false) {
			s.registry.Owning()
		}
	}()
	// A write while this goroutine holds a memory lock that other sessions wait on would hold them up for as long as the write waits
	if err := memlock.Check("write"); err != nil {
		return err
	}
	s.follow()
	s.gate.RLock()
	defer s.gate.RUnlock()
	here := writeSite(fn)
	// The changes table records this process's key with every change the transaction writes
	setWriter(s.self())
	// A process that writes sessions keeps its lock file where the others test it
	s.registry.Self().Mend()
	db, err := s.openFor(ctx, "write")
	if err != nil {
		return err
	}
	start := time.Now()
	ioRetried := false
	// When a try first met another process's live summary lock, and how long from then the write waits for it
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
			// A summary lock is a boundary a write must not cross, so the wait is the short one a summary takes to be saved, and the
			// refusal goes back once it is over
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
			// The transaction did not begin, so nothing of fn ran and a second try writes it once
			ioRetried = true
			if err := pause(ctx, elapsed, patience); err != nil {
				return err
			}
			continue
		case indexScoped(err) || schemaMalformed(err) || structural(err):
			// A file replaced underneath reads as damaged too, and a new file is never repaired in place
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

// attempt runs fn once in a transaction on the writer connection that takes the write lock as it begins, and commits it. It waits up to
// wait for the writer connection, which another write of this process may hold, and returns errWriterBusy when that runs out. SQLite
// waits up to busy for another process's lock. From its begin to its end the write is recorded as the holder of the lock, so a write that
// gives up meanwhile names it. attempt reports whether fn ran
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
	// From here until the connection goes back the write holds the writer connection, the store's writer mutex, also while it still waits
	// for another process's lock, so a write that gives up waiting for the connection names this one
	defer occupy(db, here)()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(max(busy, time.Millisecond).Milliseconds(), 10)); err != nil {
		return false, err
	}
	// The connection keeps the wait it opened with for whatever runs on it next, whatever became of the transaction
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
		// A commit SQLite refused leaves its transaction open on the connection, and every later write would begin inside it
		conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return true, err
	}
	return true, nil
}

// once runs fn in one transaction on the writer connection without trying again. It waits up to writePatience for the connection and up
// to connBusy for another process's lock. The open, the maintenance and the detach of a damaged search index use it, each with its own
// retry
func (s *store) once(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	_, err := s.attempt(ctx, db, writeSite(fn), writePatience, connBusy, fn)
	return err
}

// heldHere returns the error for a write asked for at the site that waited its whole patience for db, the writer connection of this
// process. The write of this process that holds the connection is named, with how long it has held it, whether it already holds the
// lock or still waits for another process's lock. Without one, the maintenance or the checkpoint that ran on the connection held it,
// which the log says at most once each ownerLogEvery for the file
func (s *store) heldHere(db *sql.DB, here site, patience time.Duration, err error) error {
	if held, ok := occupantOf(db); ok {
		return heldInProcess(s.path, here, held, patience, err)
	}
	if ownerDue(s.path, time.Now()) {
		log.Warn().Str("path", s.path).Str("waiter", here.String()).Dur("patience", patience).Msg("A session database write waited out its " +
			"patience for the writer connection, which maintenance, a checkpoint or a search index merge of this process held, not another " +
			"process. The caller retries or defers the write. The holder of the connection of one file is logged once every " +
			strs.Span(ownerLogEvery))
	}
	return fault.Contention(fmt.Sprintf(heldHereText, strs.Span(patience)), err)
}

// pause sleeps a jittered while before a write tries again: briefly in the first two seconds, and longer after that, never past the
// patience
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

// committed runs after a commit, once the writer connection is free again. Every so often it runs a passive checkpoint and drops old
// changes that watchers no longer read, and less often it runs a bounded search index merge
func (s *store) committed(ctx context.Context, db *sql.DB) {
	n := s.writes.Add(1)
	if n%checkpointEvery == 0 {
		s.checkpoint(ctx, db)
		if _, err := db.ExecContext(ctx, `DELETE FROM changes WHERE at < ?`, now()-changesKept.Seconds()); err != nil {
			log.Debug().Err(err).Msg("The session database could not drop old changes")
		}
	}
	if n%mergeEvery == 0 && !s.stale.Load() {
		// The write committed already, so a failed merge is only logged
		if _, err := mergeIndexes(ctx, db, mergePages, mergeCommands); err != nil {
			log.Warn().Err(err).Msg("The search index merge after a write failed")
		}
	}
}

// checkpoint copies the pages of the write-ahead log into the file without waiting for any reader or writer. It first guards the
// descriptors opened since the last guard, such as the shared memory made by the first write and the connections the readers opened. A
// file the store refuses writes to keeps its log as it is, because a damaged or replaced file must never take the pages of the log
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
		log.Debug().Str("path", path).Err(err).Msg("The guard on the session database write-ahead log is missing some of its locks")
	}
	s.mu.Lock()
	s.guard = held
	s.mu.Unlock()
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Warn().Err(err).Msg("WAL checkpoint (PASSIVE) failed")
	}
}

// indexes lists the search index tables the store keeps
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

// read returns the readers of the database. A read never waits for a write and never holds the write lock, and a read still works on a
// file with stopped writes. The database stays open until done is called, and a task that closes or rewrites the file waits for that.
// Inside OneRead under a write-ahead log it returns the database of the one read transaction OneRead holds, and done does nothing
func (s *store) read(ctx context.Context) (*sql.DB, func(), error) {
	// A read while this goroutine holds a memory lock that other sessions wait on would hold them up for as long as the read waits
	if err := memlock.Check("read"); err != nil {
		return nil, nil, err
	}
	// A read made inside OneRead reads the one view OneRead holds, and takes no reader, gate or permit of its own
	if pinned := s.pinned(ctx); pinned != nil {
		return pinned, func() {}, nil
	}
	s.follow()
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

// writing returns the writer connection for maintenance that writes outside a write of its own: a merge or an optimize of the search
// indexes, a checkpoint, a VACUUM. The writes of this process wait for the connection while the maintenance holds it. The database stays
// open until done is called, and a task that closes or rewrites the file waits for that. A file the store refuses writes to gets no
// maintenance either, with the same error a write gets: maintenance rewrites pages in place, which would add to the damage of a damaged
// file and would change a file that is no longer the one the store opened
func (s *store) writing(ctx context.Context) (*sql.DB, func(), error) {
	if err := memlock.Check("write"); err != nil {
		return nil, nil, err
	}
	s.follow()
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

// openPath opens the database when no read or write opened it yet, and returns the path of the file the store has open. A search takes
// its permit from the budget of that file, which the open enrolled the store in, so a file that never opened gets no budget
func (s *store) openPath(ctx context.Context) (string, error) {
	if err := memlock.Check("read"); err != nil {
		return "", err
	}
	s.follow()
	s.gate.RLock()
	defer s.gate.RUnlock()
	if _, err := s.openFor(ctx, "search"); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path, nil
}

// openFor returns the writer connection as open does, and opens the file when it is not open. The first open after Close closed the file
// says in the log that a read or a write of this process came after that close and opened the file again, which is how a shutdown that
// closes the store while a worker still has a write to land shows itself. use names what opened the file: a read, a write, maintenance or
// a search. A close for a restore or for another file in the settings (LetGo, follow) opens again in silence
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
		log.Warn().Str("path", path).Str("use", use).Msg("The session database was closed while a " + use + " of this process was still " +
			"on its way, so the store opened it again")
	}
	return db, nil
}
