package sessions

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// SQLite result codes distinguished by the store. Codes above 255 are extended codes with the primary code in the low byte.
const (
	codePerm     = 3
	codeBusy     = 5
	codeLocked   = 6
	codeReadOnly = 8
	codeIOErr    = 10
	codeCorrupt  = 11
	codeFull     = 13
	codeCantOpen = 14
	codeAuth     = 23
	codeNotADB   = 26
	// codeCorruptVTab indicates corruption confined to a virtual table (FTS search index).
	codeCorruptVTab = 267
	// codeForeignKey indicates a missing referenced parent row (such as a message written to a deleted session).
	codeForeignKey = 787
)

// User-facing templates for translated storage and halting errors.
const (
	busyText = "The session database at %s is busy because another connection is active. The database is intact, so try again " +
		"shortly."
	indexText = "The session search index is damaged, but the messages in %s are intact. Rebuild the index with Repair in /storage. " +
		"SQLite error: %s."
	schemaText = "The session database schema layout at %s is damaged, but its sessions are intact. Repair it in /storage. " +
		"SQLite error: %s."
	deletedWALText = "Another icebath process still has an open handle to an old copy of the session database write-ahead log at %s, so icebath stopped " +
		"saving to protect the file. No data is lost. Quit every icebath process using it, restart icebath, and preserve the -wal file."
)

// corruptWords match corruption error reports and are checked before diskWords because "database disk image is malformed" contains "disk".
var corruptWords = []string{"malformed", "file is not a database", "not a database", "database corruption", "is damaged"}

// fullWords match disk-space exhaustion errors from SQLite, OS errors, and user reports.
var fullWords = []string{"no space left on device", "not enough space", "database or disk is full", "disk full", "full disk", "enospc",
	"disk quota exceeded"}

// diskWords classify generic failing, read-only, or overloaded disk errors when earlier buckets do not match.
var diskWords = []string{"disk", "readonly", "read-only", "could not finish the write"}

// phrases fall back to substring matching in priority order when result code and typed cause do not classify an error.
var phrases = []struct {
	cause fault.Cause
	words []string
}{
	{fault.CauseTurnLease, []string{"turn lease", "so this write was refused"}},
	{fault.CauseCompressionClosed, []string{"closed by compression", "ended when its context was summarized"}},
	{fault.CauseCompression, []string{"being compressed", "compression lease", "summary lease", "is summarizing", "lost its lease"}},
	{fault.CauseDeletedWAL, []string{"old copy of the session database write-ahead log", "old write-ahead log file"}},
	{fault.CauseReplaced, []string{"was replaced underneath", "was replaced while icebath had it open"}},
	{fault.CauseCorrupt, corruptWords},
	{fault.CauseLocked, []string{"locked", "busy"}},
	{fault.CauseRowMissing, []string{"foreign key constraint failed", "was deleted while a write to it ran"}},
}

// indexTable matches FTS index and shadow table names reported in index corruption messages.
var indexTable = regexp.MustCompile(`\bmessages_fts\w*`)

// code returns the extended SQLite result code from err, or false if absent.
func code(err error) (int, bool) {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return problem.Code(), true
	}
	return 0, false
}

// message returns the lowercase SQLite error message if present, or err.Error().
func message(err error) string {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return strings.ToLower(problem.Error())
	}
	return strings.ToLower(err.Error())
}

// cited returns the formatted SQLite or fallback error message without a trailing period or result code.
func cited(err error) string {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return strings.TrimSuffix(said(problem), ".")
	}
	return strings.TrimSuffix(err.Error(), ".")
}

// holds reports whether text contains any phrase in targets.
func holds(text string, words []string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// locked reports whether err indicates SQLITE_BUSY or SQLITE_LOCKED (using error code first so FTS busy errors are not misclassified as corruption).
func locked(err error) bool {
	if err == nil {
		return false
	}
	if c, ok := code(err); ok {
		return c&0xff == codeBusy || c&0xff == codeLocked
	}
	return holds(message(err), []string{"locked", "busy"})
}

// contention reports whether err is a transient lock wait (ErrContention or unattributed busy/locked SQLite error).
func contention(err error) bool {
	if errors.Is(err, fault.ErrContention) {
		return true
	}
	if fault.CauseOf(err) != fault.CauseUnknown {
		return false
	}
	return locked(err)
}

// noMoreRows reports whether SQLite returned an interrupted WAL scan step safe for retry.
func noMoreRows(err error) bool {
	return err != nil && strings.Contains(message(err), "no more rows available")
}

// diskFull reports whether err indicates disk exhaustion (ErrDiskFull, SQLITE_FULL, OS disk-full/quota errors, or matching text).
func diskFull(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fault.ErrDiskFull) || systemFull(err) {
		return true
	}
	if c, ok := code(err); ok && c&0xff == codeFull {
		return true
	}
	return holds(message(err), fullWords)
}

// indexScoped reports whether corruption is confined to an FTS search index recoverable by index repair.
func indexScoped(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fault.ErrIndexCorrupt) {
		return true
	}
	if c, ok := code(err); ok {
		return c == codeCorruptVTab
	}
	text := message(err)
	if strings.Contains(text, "search index is damaged") {
		return true
	}
	if !indexTable.MatchString(text) {
		return false
	}
	return strings.HasPrefix(text, "fts5:") && strings.Contains(text, "corrupt") || holds(text, corruptWords)
}

// schemaMalformed reports whether err indicates a SQLite schema catalog error rather than corrupted data pages.
func schemaMalformed(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fault.ErrMalformedSchema) {
		return true
	}
	if _, ok := code(err); !ok {
		return false
	}
	return strings.Contains(message(err), "malformed database schema")
}

// classify maps err to a fault.Cause using typed cause, SQLite code, phrase order, and disk error fallbacks.
func classify(err error) fault.Cause {
	if err == nil {
		return fault.CauseUnknown
	}
	if cause := fault.CauseOf(err); cause != fault.CauseUnknown {
		return cause
	}
	if indexScoped(err) {
		return fault.CauseIndex
	}
	if c, ok := code(err); ok {
		switch {
		case c&0xff == codeBusy || c&0xff == codeLocked:
			return fault.CauseLocked
		case c&0xff == codeCorrupt || c&0xff == codeNotADB:
			return fault.CauseCorrupt
		case c == codeForeignKey:
			return fault.CauseRowMissing
		}
	}
	text := message(err)
	for _, phrase := range phrases {
		if holds(text, phrase.words) {
			return phrase.cause
		}
	}
	if diskFull(err) || holds(text, diskWords) {
		return fault.CauseDisk
	}
	return fault.CauseUnknown
}

// translate wraps SQLite errors into fault.StoreError (latching structural corruption on path), returning non-SQLite or already-wrapped errors unchanged.
func translate(path string, err error) error {
	if err == nil {
		return nil
	}
	problem, ok := errors.AsType[*sqlite.Error](err)
	if !ok || errors.Is(err, fault.ErrPersistence) {
		return err
	}
	noteDamage(path, err)
	primary := problem.Code() & 0xff
	text := message(err)
	switch {
	case diskFull(err):
		return &fault.StoreError{Kind: fault.ErrDiskFull, Text: fmt.Sprintf(fullText, filepath.Dir(path)), Err: err}
	case locked(err) || noMoreRows(err):
		return fault.Contention(fmt.Sprintf(busyText, path), err)
	case primary == codeIOErr || strings.Contains(text, "disk i/o error"):
		return &fault.StoreError{Kind: fault.ErrTransient, Text: fmt.Sprintf(diskText, path), Err: err}
	case indexScoped(err):
		return &fault.StoreError{Kind: fault.ErrIndexCorrupt, Text: fmt.Sprintf(indexText, path, cited(err)), Err: err}
	case schemaMalformed(err):
		return &fault.StoreError{Kind: fault.ErrMalformedSchema, Text: fmt.Sprintf(schemaText, path, cited(err)), Err: err}
	case classify(err) == fault.CauseCorrupt:
		return &fault.StoreError{Kind: fault.ErrCorrupt, Text: fmt.Sprintf(corruptText, path, cited(err)), Err: err}
	case primary == codeCantOpen || strings.Contains(text, "unable to open database file"):
		return &fault.StoreError{Kind: fault.ErrUnavailable, Text: fmt.Sprintf(cantOpenText, path, filepath.Dir(path)), Err: err}
	case primary == codePerm || primary == codeReadOnly || primary == codeAuth:
		return &fault.StoreError{Kind: fault.ErrPermanent, Text: fmt.Sprintf(readOnlyText, path), Err: err}
	}
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: fmt.Sprintf(failedText, path, cited(err)), Err: err}
}

// replaced returns ErrHalted/ErrReplaced when another file replaced the open database file.
func replaced() error {
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrReplaced})
}

// lostLog returns ErrHalted/ErrDeletedWAL/ErrReplaced when another live process still uses a deleted WAL generation.
func lostLog(path string) error {
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrDeletedWAL, Text: fmt.Sprintf(deletedWALText, path)})
}
