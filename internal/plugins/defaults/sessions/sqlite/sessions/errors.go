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

// SQLite result codes the store tells apart. A code above 255 is an extended code, and its low byte is the primary code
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
	// codeCorruptVTab is damage that SQLite confines to a virtual table, which in this store is a search index
	codeCorruptVTab = 267
	// codeForeignKey is a row that names a session that is no longer there, such as a message written to a deleted session
	codeForeignKey = 787
)

// Sentences for the failures that translate and the halting errors name, written so the user can act on them
const (
	busyText = "The session database at %s is busy, because another connection holds it. The database itself is fine, so try again in " +
		"a moment."
	indexText = "The session search index is damaged, but the messages in %s are intact. Rebuild the index with Repair in /storage. " +
		"SQLite said: %s."
	schemaText = "The layout of the session database at %s is damaged, but the sessions in it are intact. Repair it in /storage. " +
		"SQLite said: %s."
	deletedWALText = "Another icebath process still holds an old copy of the session database write-ahead log at %s, so icebath stopped " +
		"saving to keep the file safe. Nothing is lost. Quit every icebath process using it, then start icebath again, and keep the " +
		"-wal file."
)

// corruptWords are the words of a report of a damaged database file. They are read before the disk words, because "database disk image
// is malformed" holds the word disk and is damage, not a full disk
var corruptWords = []string{"malformed", "file is not a database", "not a database", "database corruption", "is damaged"}

// fullWords are the words of a report of a disk that can't take another write: SQLite's SQLITE_FULL, the system's errors for no space
// and for a used up quota, and the words people and tools write for them
var fullWords = []string{"no space left on device", "not enough space", "database or disk is full", "disk full", "full disk", "enospc",
	"disk quota exceeded"}

// diskWords place an error in the disk bucket when no earlier bucket took it: a failing, read-only or overloaded disk
var diskWords = []string{"disk", "readonly", "read-only", "could not finish the write"}

// phrases place an error by its words when its result code and its type did not, tried in this order. Each bucket has SQLite's words and
// the words of the store's own sentences for it, so an error that crossed a process boundary as text keeps its bucket
var phrases = []struct {
	cause fault.Cause
	words []string
}{
	{fault.CauseTurnLease, []string{"turn lease", "so this write was refused"}},
	{fault.CauseCompressionClosed, []string{"closed by compression", "ended when its context was summarized"}},
	{fault.CauseCompression, []string{"being compressed", "compression lease", "summary lease", "is summarizing", "lost its lease"}},
	{fault.CauseDeletedWAL, []string{"old copy of the session database write-ahead log"}},
	{fault.CauseReplaced, []string{"was replaced underneath", "was replaced while icebath had it open"}},
	{fault.CauseCorrupt, corruptWords},
	{fault.CauseLocked, []string{"locked", "busy"}},
	{fault.CauseRowMissing, []string{"foreign key constraint failed", "was deleted while a write to it ran"}},
}

// indexTable matches the name of a search index table or one of its shadow tables, which SQLite names in its reports of index damage
var indexTable = regexp.MustCompile(`\bmessages_fts\w*`)

// code returns the result code SQLite gave for err, the extended code where SQLite has one, and false when no SQLite error is in the
// chain of err
func code(err error) (int, bool) {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return problem.Code(), true
	}
	return 0, false
}

// message returns the lowercase text that classification reads: what SQLite said when a SQLite error is in the chain of err, and the
// error text otherwise
func message(err error) string {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return strings.ToLower(problem.Error())
	}
	return strings.ToLower(err.Error())
}

// cited returns what SQLite said in err without the number of its result code, or the error text when SQLite did not raise err. Damage
// is latched and reported with it
func cited(err error) string {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return strings.TrimSuffix(said(problem), ".")
	}
	return strings.TrimSuffix(err.Error(), ".")
}

// holds reports whether text has one of the words in it
func holds(text string, words []string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// locked reports whether SQLite says another connection holds the database: SQLITE_BUSY or SQLITE_LOCKED. A known result code decides,
// because SQLite keeps SQLITE_BUSY when a search index loses a race while it connects and puts other words in the text. Only an error
// without a code is read by its words
func locked(err error) bool {
	if err == nil {
		return false
	}
	if c, ok := code(err); ok {
		return c&0xff == codeBusy || c&0xff == codeLocked
	}
	return holds(message(err), []string{"locked", "busy"})
}

// contention reports whether err is a wait for another writer, which a wait and a retry can clear: the store's contention error, and,
// for an error that declares no other cause, SQLite saying that the database is locked or busy
func contention(err error) bool {
	if errors.Is(err, fault.ErrContention) {
		return true
	}
	if fault.CauseOf(err) != fault.CauseUnknown {
		return false
	}
	return locked(err)
}

// noMoreRows reports whether SQLite gave up a step of a statement on a write-ahead log that another writer was appending to. The step
// can be run again, the way a locked database can
func noMoreRows(err error) bool {
	return err != nil && strings.Contains(message(err), "no more rows available")
}

// diskFull reports whether err says the disk can't take another write: ErrDiskFull, SQLITE_FULL, the system's error for a full disk or
// a used up quota, or the words of one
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

// indexScoped reports whether SQLite confined the damage in err to a search index, which a rebuild of the index recovers while the
// messages stay intact. A known result code decides: SQLITE_CORRUPT_VTAB is index damage even with the generic words of a malformed
// image, and any other code fails closed even when the words name an index table. Only an error without a code is read by its words, and
// then only a report of damage that names an index table, or the store's own sentence for index damage, counts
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

// schemaMalformed reports whether SQLite says the schema catalog is malformed, such as a table declared twice. The rows are intact and a
// repair of the catalog recovers. Only SQLite's own words for the catalog count, because its generic report of a malformed image can come
// from any page of the file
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

// classify returns the cause bucket for err: the cause that an error of the fault family declares; then index damage, lock contention,
// file damage and a missing session row by SQLite's result code; then the words of the phrases in their order; then a full, failing or
// read-only disk. CauseUnknown is the answer for nil and for every error no rule places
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

// translate returns the error of the fault family for a SQLite error that the store met on the database at path, so no driver error
// crosses the store boundary without its kind: a full disk, then contention, a failing disk, index damage, a malformed catalog, file
// damage, a file that can't be opened, and every other failure as permanent. The SQLite error stays in the chain for errors.As. Structural
// damage is latched for path on the way, so every opener in the process reports the file as damaged. An error that is already in the
// family, and an error SQLite did not raise, are returned unchanged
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

// replaced returns the error that stops writes once the file at the database path is no longer the file the store opened, because another
// file was copied or moved over it: ErrReplaced, which sessions.ErrHalted also matches
func replaced() error {
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrReplaced})
}

// lostLog returns the error that stops writes while another live process holds a deleted generation of the write-ahead log of the
// database at path, because a write through this handle would start a second log beside it: ErrDeletedWAL, which ErrReplaced and
// sessions.ErrHalted also match
func lostLog(path string) error {
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrDeletedWAL, Text: fmt.Sprintf(deletedWALText, path)})
}
