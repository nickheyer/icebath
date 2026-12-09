package sessions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// probeWait is the longest the probe read waits for a connection that holds the database, so a probe never queues behind a writer
const probeWait = time.Second

// damage is the latch of structural damage: the database files that an opener in this process found damaged outside the search index and
// the schema catalog, by resolved path, each with the first damage SQLite reported for it. Every store and every other opener in the
// process share it, so a second handle on a damaged file reports the damage as the first does. Nothing is written to disk, because the
// file it would describe is the damaged one. An entry stays until the process exits, or until a repair or a restore in the process
// replaces the file and verifies the new one
var damage = struct {
	sync.Mutex
	found map[string]string
}{found: map[string]string{}}

// latch records the database at path as structurally damaged for the life of the process. The first reason is kept, and the damage is
// logged once
func latch(path, reason string) {
	if path == "" {
		return
	}
	key := fsx.Written(path)
	damage.Lock()
	_, seen := damage.found[key]
	if !seen {
		damage.found[key] = reason
	}
	damage.Unlock()
	if !seen {
		log.Error().Str("path", path).Str("reason", reason).Msg("The session database is damaged outside its search index, so icebath " +
			"reports it as damaged until a repair or a restore replaces it, or until icebath restarts. Repair it in /storage, or see what " +
			"can be rescued with Rescue there")
	}
}

// latched returns the first damage recorded for the database at path, and false while the path is not latched. With nothing latched in
// the process it answers without resolving the path
func latched(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	damage.Lock()
	none := len(damage.found) == 0
	damage.Unlock()
	if none {
		return "", false
	}
	key := fsx.Written(path)
	damage.Lock()
	defer damage.Unlock()
	reason, ok := damage.found[key]
	return reason, ok
}

// unlatch forgets the damage recorded for the database at path. A repair or a restore calls it once it replaced the file and verified the
// new one, and so does LetGo, which drops every fact the store learned about its files
func unlatch(path string) {
	if path == "" {
		return
	}
	key := fsx.Written(path)
	damage.Lock()
	defer damage.Unlock()
	delete(damage.found, key)
}

// structural reports whether err is damage to the database file outside the search index and the schema catalog, which neither an index
// rebuild nor a catalog repair recovers: an error SQLite raised that classifies as corrupt, or the store's own quarantine
func structural(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fault.ErrQuarantined) {
		return true
	}
	if _, ok := code(err); !ok {
		return false
	}
	return !indexScoped(err) && !schemaMalformed(err) && classify(err) == fault.CauseCorrupt
}

// noteDamage latches the database at path when err is structural damage, and reports whether it was. Index damage, a malformed catalog
// and every other failure leave the latch as it is, because each has its own repair or clears on its own
func noteDamage(path string, err error) bool {
	if !structural(err) {
		return false
	}
	latch(path, cited(err))
	return true
}

// quarantined latches the database at path for the structural damage that SQLite raised as cause, and returns the error that refuses every
// later write to the file: ErrQuarantined with what SQLite said, cause in its chain, and sessions.ErrHalted matching it, so the agent sets
// its unsaved messages aside
func quarantined(path string, cause error) error {
	reason := cited(cause)
	latch(path, reason)
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrQuarantined, Text: fmt.Sprintf(corruptText, path, reason), Err: cause})
}

// damaged returns the error that refuses a write to the database at path once any opener in the process latched the file, and nil while
// the path is not latched. The handle that writes needs no damage of its own to refuse
func damaged(path string) error {
	reason, ok := latched(path)
	if !ok {
		return nil
	}
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrQuarantined, Text: fmt.Sprintf(corruptText, path, reason)})
}

// Health returns how the store is doing: the damage the process latched for the database file the settings name, and a probe that reads
// the file without creating, migrating or repairing it
func (s *store) Health() sessions.Health {
	return vitals{s}
}

// vitals answers the health of the store
type vitals struct{ s *store }

// State answers StateCorrupt once an opener in the process latched the database file the settings name, or once the store's own handle
// on that file stopped its writes for structural damage it met, and StateOK otherwise. It reads the settings and the memory of the
// process, never the file
func (v vitals) State() sessions.State {
	path, err := v.s.file()
	if err != nil {
		return sessions.StateOK
	}
	if _, ok := latched(path); ok || v.s.stopped(path) {
		return sessions.StateCorrupt
	}
	return sessions.StateOK
}

// Probe reads the database file the settings name, without creating, migrating or repairing it. A file that is not there yet answers
// ProbeOK with DetailUninitialized, and a damaged file answers ProbeDegraded with DetailCorrupt without a read. Otherwise a connection of
// its own that can't write reads SQLite's catalog and the first row of the sessions table. A read that meets structural damage latches
// the file and answers DetailCorrupt, and any other failure answers ProbeDegraded with the kind of the error
func (v vitals) Probe(ctx context.Context) sessions.Probe {
	path, err := v.s.file()
	if err != nil {
		return sessions.Probe{Status: sessions.ProbeDegraded, Detail: kindOf(err)}
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return sessions.Probe{Status: sessions.ProbeOK, Detail: sessions.DetailUninitialized}
	} else if err != nil {
		return sessions.Probe{Status: sessions.ProbeDegraded, Detail: kindOf(err)}
	}
	if v.State() == sessions.StateCorrupt {
		return sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}
	}
	if err := look(ctx, path); err != nil {
		if noteDamage(path, err) {
			return sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt}
		}
		return sessions.Probe{Status: sessions.ProbeDegraded, Detail: kindOf(err)}
	}
	return sessions.Probe{Status: sessions.ProbeOK}
}

// stopped reports whether the store has the database at path open with its writes stopped for structural damage that its own handle met
func (s *store) stopped(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.halted != nil && s.path == path && classify(s.halted) == fault.CauseCorrupt
}

// look runs the probe read on the database at path through a connection of its own that can't write: SQLite's catalog, then the first
// row of the sessions table read from the table itself when the table is there, so damage at the root of the table shows. A file
// without tables yet reads cleanly
func look(ctx context.Context, path string) error {
	address, err := readOnly(path)
	if err != nil {
		return err
	}
	// The probe's connection counts as open on the file until it closes, so no raw read of the file's bytes in this process runs under it
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`).Scan(&tables); err != nil {
		return err
	}
	if tables == 0 {
		return nil
	}
	var one int
	if err := db.QueryRowContext(ctx, `SELECT 1 FROM sessions NOT INDEXED LIMIT 1`).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// readOnly returns the address that opens the database at path for reads alone: SQLite never creates the file and refuses every write on
// the connection, and a statement waits probeWait at most for a connection that holds the database
func readOnly(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	slashed := filepath.ToSlash(fsx.Resolved(abs))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	query := url.Values{"mode": {"ro"}, "_pragma": {fmt.Sprintf("busy_timeout(%d)", probeWait.Milliseconds()), "query_only(1)"}}
	return (&url.URL{Scheme: "file", Path: slashed}).String() + "?" + query.Encode(), nil
}

// kindOf names the error that a failed probe met, for the probe detail: SQLite's name for the result code, such as SQLITE_BUSY, when
// SQLite raised the error, and the error at the root of its chain otherwise, such as permission denied
func kindOf(err error) string {
	if problem, ok := errors.AsType[*sqlite.Error](err); ok {
		return codeName(problem.Code())
	}
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return err.Error()
		}
		err = inner
	}
}

// codeName returns SQLite's name for a result code, and the name of its primary code for an extended code that SQLite names no other way
func codeName(number int) string {
	for _, c := range []int{number, number & 0xff} {
		text := sqlite.ErrorCodeString[c]
		if open := strings.LastIndex(text, "("); open >= 0 && strings.HasSuffix(text, ")") {
			return text[open+1 : len(text)-1]
		}
	}
	return "SQLite result code " + strconv.Itoa(number)
}

// noted latches the database at path when err is structural damage, and returns err as it is
func noted(path string, err error) error {
	if err != nil {
		noteDamage(path, err)
	}
	return err
}

// noting opens the reader connections of the database at path, each one noting the damage it meets. A reader is often the only one to
// meet structural damage, such as the session list read on a store nobody writes to, so every failure a reader returns is noted at the
// connection, whatever store verb ran the read and whatever it does with the error after
type noting struct {
	driver.Connector
	path string
}

// readerConn is the set of methods the connections of the SQLite driver have and the readers use
type readerConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

// readerStmt is the set of methods the prepared statements of the SQLite driver have
type readerStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

// Connect opens one reader connection. An open that fails is noted too, since a file whose first page is damaged fails there
func (n noting) Connect(ctx context.Context) (driver.Conn, error) {
	opened, err := n.Connector.Connect(ctx)
	if err != nil {
		return nil, noted(n.path, err)
	}
	conn, ok := opened.(readerConn)
	if !ok {
		opened.Close()
		return nil, fmt.Errorf("The SQLite driver opened a reader of the session database at %s without the methods a reader needs, so "+
			"icebath can't read the database. Reinstall icebath.", n.path)
	}
	return &notedConn{readerConn: conn, path: n.path}, nil
}

// notedConn is one reader connection that notes the damage its statements, transactions and rows meet
type notedConn struct {
	readerConn
	path string
}

func (c *notedConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.readerConn.Prepare(query)
	return c.statement(stmt, err)
}

func (c *notedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.readerConn.PrepareContext(ctx, query)
	return c.statement(stmt, err)
}

// statement returns the prepared statement noting the damage it meets, or the failure to prepare it, noted
func (c *notedConn) statement(stmt driver.Stmt, err error) (driver.Stmt, error) {
	if err != nil {
		return nil, noted(c.path, err)
	}
	prepared, ok := stmt.(readerStmt)
	if !ok {
		stmt.Close()
		return nil, fmt.Errorf("The SQLite driver prepared a statement on the session database at %s without the methods a reader needs, "+
			"so icebath can't read the database. Reinstall icebath.", c.path)
	}
	return &notedStmt{readerStmt: prepared, path: c.path}, nil
}

func (c *notedConn) Begin() (driver.Tx, error) {
	tx, err := c.readerConn.Begin()
	if err != nil {
		return nil, noted(c.path, err)
	}
	return &notedTx{Tx: tx, path: c.path}, nil
}

func (c *notedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.readerConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, noted(c.path, err)
	}
	return &notedTx{Tx: tx, path: c.path}, nil
}

func (c *notedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.readerConn.ExecContext(ctx, query, args)
	return result, noted(c.path, err)
}

func (c *notedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.readerConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, noted(c.path, err)
	}
	return &notedRows{Rows: rows, path: c.path}, nil
}

func (c *notedConn) Ping(ctx context.Context) error {
	return noted(c.path, c.readerConn.Ping(ctx))
}

// notedStmt is a prepared statement of a reader connection that notes the damage it meets
type notedStmt struct {
	readerStmt
	path string
}

func (s *notedStmt) Exec(args []driver.Value) (driver.Result, error) {
	result, err := s.readerStmt.Exec(args)
	return result, noted(s.path, err)
}

func (s *notedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	result, err := s.readerStmt.ExecContext(ctx, args)
	return result, noted(s.path, err)
}

func (s *notedStmt) Query(args []driver.Value) (driver.Rows, error) {
	rows, err := s.readerStmt.Query(args)
	if err != nil {
		return nil, noted(s.path, err)
	}
	return &notedRows{Rows: rows, path: s.path}, nil
}

func (s *notedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.readerStmt.QueryContext(ctx, args)
	if err != nil {
		return nil, noted(s.path, err)
	}
	return &notedRows{Rows: rows, path: s.path}, nil
}

// notedTx is a read transaction of a reader connection that notes the damage its end meets
type notedTx struct {
	driver.Tx
	path string
}

func (t *notedTx) Commit() error   { return noted(t.path, t.Tx.Commit()) }
func (t *notedTx) Rollback() error { return noted(t.path, t.Tx.Rollback()) }

// notedRows is the result of a read that notes the damage a step meets, which is where SQLite reports a damaged page it reaches only
// while it walks the rows. The column types of the driver come through as the driver gives them
type notedRows struct {
	driver.Rows
	path string
}

// Next reads the next row. The end of the rows is no damage and passes through as it is
func (r *notedRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == io.EOF {
		return err
	}
	return noted(r.path, err)
}

func (r *notedRows) ColumnTypeDatabaseTypeName(index int) string {
	if typed, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return typed.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *notedRows) ColumnTypeLength(index int) (int64, bool) {
	if typed, ok := r.Rows.(driver.RowsColumnTypeLength); ok {
		return typed.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *notedRows) ColumnTypeNullable(index int) (bool, bool) {
	if typed, ok := r.Rows.(driver.RowsColumnTypeNullable); ok {
		return typed.ColumnTypeNullable(index)
	}
	return false, false
}

func (r *notedRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	if typed, ok := r.Rows.(driver.RowsColumnTypePrecisionScale); ok {
		return typed.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}

func (r *notedRows) ColumnTypeScanType(index int) reflect.Type {
	if typed, ok := r.Rows.(driver.RowsColumnTypeScanType); ok {
		return typed.ColumnTypeScanType(index)
	}
	return reflect.TypeFor[any]()
}
