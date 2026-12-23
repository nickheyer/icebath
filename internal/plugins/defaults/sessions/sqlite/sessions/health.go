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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// probeWait caps how long a health probe waits for a locked database before failing instead of queuing behind a writer.
const probeWait = time.Second

// damage tracks database paths (by canonical path) that encountered non-index, non-schema structural corruption in this process.
// The map is made by the first latch.
var damage struct {
	sync.Mutex
	found map[string]string
}

// latch records structural database corruption for path once per process and logs an error.
func latch(path, reason string) {
	if path == "" {
		return
	}
	key := fsx.Written(path)
	damage.Lock()
	_, seen := damage.found[key]
	if !seen {
		if damage.found == nil {
			damage.found = map[string]string{}
		}
		damage.found[key] = reason
	}
	damage.Unlock()
	if !seen {
		log.Error().Str("path", path).Str("reason", reason).Msg("Session database is structurally damaged; icebath will report it " +
			"as corrupt until repaired, restored, or restarted (use /storage repair or /storage rescue)")
	}
}

// latched returns the first recorded structural corruption reason for path, if any.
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

// unlatch clears any recorded structural corruption for path after repair, restore, or LetGo.
func unlatch(path string) {
	if path == "" {
		return
	}
	key := fsx.Written(path)
	damage.Lock()
	defer damage.Unlock()
	delete(damage.found, key)
}

// structural reports whether err indicates structural database corruption outside search indexes and sqlite_master.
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

// noteDamage latches path if err indicates structural corruption and reports whether it did.
func noteDamage(path string, err error) bool {
	if !structural(err) {
		return false
	}
	latch(path, cited(err))
	return true
}

// quarantined latches path for structural corruption and returns a halted StoreError wrapping ErrQuarantined and cause.
func quarantined(path string, cause error) error {
	reason := cited(cause)
	latch(path, reason)
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrQuarantined, Text: fmt.Sprintf(corruptText, path, reason), Err: cause})
}

// damaged returns a halted StoreError if path is already latched as structurally corrupt, or nil otherwise.
func damaged(path string) error {
	reason, ok := latched(path)
	if !ok {
		return nil
	}
	return sessions.Halted(&fault.StoreError{Kind: fault.ErrQuarantined, Text: fmt.Sprintf(corruptText, path, reason)})
}

// Health returns a sessions.Health view backed by the process corruption latch and a read-only database probe.
func (s *store) Health() sessions.Health {
	return vitals{s}
}

// vitals implements sessions.Health for a store.
type vitals struct{ s *store }

// State returns StateCorrupt if path is latched in process memory or this store halted on structural corruption, and StateOK otherwise.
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

// Probe performs a non-creating, read-only health check on the configured database file and latches structural damage if found.
// Structural damage, found now or latched before, reports DetailCorrupt with the error every write to the file now meets: a halted
// fault.ErrQuarantined (also fault.ErrCorrupt) naming the file and the damage. Any other read failure reports its SQLite code name
// with the failure as the store classifies it (translate), so a caller can tell damage confined to the search index or the schema
// layout, or a lock another writer holds, from damage to the sessions.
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
		return sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt, Err: v.s.corruption(path)}
	}
	if err := look(ctx, path); err != nil {
		if structural(err) {
			return sessions.Probe{Status: sessions.ProbeDegraded, Detail: sessions.DetailCorrupt, Err: quarantined(path, err)}
		}
		return sessions.Probe{Status: sessions.ProbeDegraded, Detail: kindOf(err), Err: translate(path, err)}
	}
	return sessions.Probe{Status: sessions.ProbeOK}
}

// stopped reports whether the store halted writes on path due to structural corruption.
func (s *store) stopped(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.halted != nil && s.path == path && classify(s.halted) == fault.CauseCorrupt
}

// corruption returns the halted error writes to path meet because of structural damage: the damage latched for the file, or the
// corruption this handle halted on. It returns nil when neither holds.
func (s *store) corruption(path string) error {
	if err := damaged(path); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.halted != nil && s.path == path && classify(s.halted) == fault.CauseCorrupt {
		return s.halted
	}
	return nil
}

// look opens a read-only connection to path and queries sqlite_master and the sessions table root to detect structural corruption.
func look(ctx context.Context, path string) error {
	address, err := readOnly(path)
	if err != nil {
		return err
	}
	// Register the active probe connection so in-process raw file reads wait for it to close.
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

// readOnly builds a read-only SQLite file URI with query_only(1) and a probeWait busy timeout.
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

// kindOf extracts the SQLite error code name or root unwrapped error string for probe diagnostics.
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

// codeName returns SQLite's constant name for number, falling back to its primary error code or numeric value.
func codeName(number int) string {
	for _, c := range []int{number, number & 0xff} {
		text := sqlite.ErrorCodeString[c]
		if open := strings.LastIndex(text, "("); open >= 0 && strings.HasSuffix(text, ")") {
			return text[open+1 : len(text)-1]
		}
	}
	return "SQLite result code " + strconv.Itoa(number)
}

// noted latches structural damage on path if err indicates corruption, then returns err unchanged.
func noted(path string, err error) error {
	if err != nil {
		noteDamage(path, err)
	}
	return err
}

// noting wraps a SQLite connector so every reader connection, statement, transaction, and row iterator latches structural damage on path.
type noting struct {
	driver.Connector
	path string
}

// readerConn lists the database/sql/driver interfaces required on wrapped reader connections.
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

// readerStmt lists the database/sql/driver interfaces required on wrapped prepared statements.
type readerStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

// Connect opens a wrapped reader connection and latches any corruption encountered during connect.
func (n noting) Connect(ctx context.Context) (driver.Conn, error) {
	opened, err := n.Connector.Connect(ctx)
	if err != nil {
		return nil, noted(n.path, err)
	}
	conn, ok := opened.(readerConn)
	if !ok {
		opened.Close()
		return nil, fmt.Errorf("SQLite driver opened a reader connection for %s without the required driver interfaces; "+
			"reinstall icebath.", n.path)
	}
	return &notedConn{readerConn: conn, path: n.path}, nil
}

// notedConn wraps a driver connection to latch structural damage on errors.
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

// statement wraps a prepared statement or latches any prepare error.
func (c *notedConn) statement(stmt driver.Stmt, err error) (driver.Stmt, error) {
	if err != nil {
		return nil, noted(c.path, err)
	}
	prepared, ok := stmt.(readerStmt)
	if !ok {
		stmt.Close()
		return nil, fmt.Errorf("SQLite driver prepared a statement for %s without the required driver interfaces; "+
			"reinstall icebath.", c.path)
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

// notedStmt wraps a prepared statement to latch structural damage on execution or query.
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

// notedTx wraps a read transaction to latch structural damage on commit or rollback.
type notedTx struct {
	driver.Tx
	path string
}

func (t *notedTx) Commit() error   { return noted(t.path, t.Tx.Commit()) }
func (t *notedTx) Rollback() error { return noted(t.path, t.Tx.Rollback()) }

// notedRows wraps driver.Rows to latch structural damage encountered while iterating rows, forwarding column metadata interfaces.
type notedRows struct {
	driver.Rows
	path string
}

// Next advances to the next row, forwarding io.EOF without latching.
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
