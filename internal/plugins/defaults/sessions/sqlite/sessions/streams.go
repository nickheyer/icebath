package sessions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
)

// Probe read helpers running caller callbacks: store-wide scans yielding rows incrementally, and OneRead preserving a consistent snapshot
// across multiple reads. Each acquires a reader under the store gate and releases the gate before invoking the callback so writes or
// database reopens never block on caller execution. Checked-out readers stay valid until returned, even if the store closes its pool
// concurrently.

func (s *store) CallsNaming(ctx context.Context, since time.Time, word string, each func(session, calls string) error) error {
	after, args := sinceClause(since)
	var session, calls string
	return s.stream(ctx, `SELECT session_id, tool_calls FROM messages WHERE role = 'assistant' AND tool_calls IS NOT NULL
		AND tool_calls LIKE ? ESCAPE '\'`+after, append([]any{"%" + escapeLike(word) + "%"}, args...), []any{&session, &calls},
		func() error { return each(session, calls) })
}

func (s *store) ResultsHolding(ctx context.Context, since time.Time, words []string, each func(session, call, tool, text string) error) error {
	if len(words) == 0 {
		return nil
	}
	after, args := sinceClause(since)
	holds := make([]string, len(words))
	for i, word := range words {
		holds[i] = `content LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(word)+"%")
	}
	var session, call, tool, text string
	return s.stream(ctx, `SELECT session_id, tool_call_id, COALESCE(tool_name, ''), COALESCE(content, '') FROM messages
		WHERE role = 'tool' AND tool_call_id IS NOT NULL`+after+` AND (`+strings.Join(holds, " OR ")+`)`, args,
		[]any{&session, &call, &tool, &text}, func() error { return each(session, call, tool, text) })
}

// sinceClause builds a SQL timestamp filter predicate (non-zero lower bound inclusive) and its bound argument.
func sinceClause(since time.Time) (string, []any) {
	if since.IsZero() {
		return "", nil
	}
	return ` AND timestamp >= ?`, []any{seconds(since)}
}

// stream executes query on a reader, scans each row into dest, and invokes deliver until exhaustion or error. Delivery errors abort
// immediately and propagate unchanged. Transient disk I/O errors before delivering any row retry up to readRetries times after
// readBackoff; once any row is delivered, errors return immediately to avoid duplicates. LIKE in SQLite is ASCII case-insensitive.
func (s *store) stream(ctx context.Context, query string, args, dest []any, deliver func() error) error {
	for attempt := 0; ; attempt++ {
		handed, stopped, again, err := s.streamOnce(ctx, query, args, dest, deliver)
		if stopped != nil {
			return stopped
		}
		if err == nil || handed || !again || attempt >= readRetries || !transientRead(err) {
			return err
		}
		if err := waitRead(ctx); err != nil {
			return err
		}
	}
}

// streamOnce runs a single scan attempt, returning whether any row was delivered, any delivery error, and whether disk I/O errors are
// retryable (false if the error happened while opening the database).
func (s *store) streamOnce(ctx context.Context, query string, args, dest []any, deliver func() error) (handed bool, stopped error, again bool,
	err error) {
	var conn *sql.Conn
	var path string
	opened, err := s.readOnce(ctx, func(db *sql.DB) error {
		s.mu.Lock()
		path = s.path
		s.mu.Unlock()
		var err error
		conn, err = db.Conn(ctx)
		return err
	})
	if err != nil {
		return false, nil, opened, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return false, nil, true, translate(path, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return handed, nil, true, translate(path, err)
		}
		handed = true
		if failed := deliver(); failed != nil {
			return true, failed, false, nil
		}
	}
	return handed, nil, true, translate(path, rows.Err())
}

// waitRead pauses for readBackoff before retrying a read, returning ctx.Err() if the context cancels first.
func waitRead(ctx context.Context) error {
	timer := time.NewTimer(readBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// OneRead executes read against a consistent view of the store (matching upstream read_snapshot). Under WAL, the view is a single read
// transaction attached to ctx so nested reads and nested OneRead calls reuse it without blocking concurrent writes; it remains consistent
// unless the read transaction ends early and a write lands afterward. Under a rollback journal, no transaction is pinned so writes do not
// deadlock; consistency is checked via the file header change counter. Reopening the database invalidates the view. Transient disk I/O
// errors before read runs trigger retries; read itself runs once. pinned reports whether WAL pinning was used. Nil read performs a no-op
// check against a fresh view.
func (s *store) OneRead(ctx context.Context, read func(ctx context.Context) error) (bool, bool, error) {
	if read == nil {
		read = func(context.Context) error { return nil }
	}
	if v := viewIn(ctx, s); v != nil {
		if err := read(ctx); err != nil {
			return false, v.db != nil, translate(v.path, err)
		}
		return v.holds(ctx), v.db != nil, nil
	}
	for attempt := 0; ; attempt++ {
		ran, held, pinned, again, err := s.oneRead(ctx, read)
		if err == nil || ran || !again || attempt >= readRetries || !transientRead(err) {
			return held, pinned, err
		}
		if err := waitRead(ctx); err != nil {
			return false, false, err
		}
	}
}

// oneRead executes one attempt of OneRead, reporting whether read ran, whether the view remained consistent, whether pinning was active,
// and whether setup disk I/O errors are retryable.
func (s *store) oneRead(ctx context.Context, read func(ctx context.Context) error) (ran, held, pinned, again bool, err error) {
	v := &readView{s: s}
	var conn *sql.Conn
	opened, err := s.readOnce(ctx, func(db *sql.DB) error {
		s.mu.Lock()
		wal := s.mode == sqliteconfig.WAL
		v.path, v.reader = s.path, s.reader
		s.mu.Unlock()
		if !wal {
			v.counter, v.known = changeCounter(v.path)
			return nil
		}
		var err error
		conn, err = db.Conn(ctx)
		return err
	})
	if err != nil {
		return false, false, false, opened, err
	}
	if conn == nil {
		defer v.close()
		if err := read(context.WithValue(ctx, viewKey{s: s}, v)); err != nil {
			return true, false, false, false, translate(v.path, err)
		}
		return true, v.holds(ctx), false, false, nil
	}
	pinned = true
	defer conn.Close()
	entered := false
	failed := conn.Raw(func(driverConn any) (released error) {
		entered = true
		base, ok := driverConn.(readerConn)
		if !ok {
			err = fmt.Errorf("SQLite driver returned a reader for %s missing required methods; cannot read the database. Reinstall icebath.", v.path)
			return err
		}
		v.pin(base)
		// Never return a reader if transaction rollback fails, preventing subsequent reads from seeing stale view state.
		defer func() {
			if !v.end(ctx) {
				released = errors.Join(released, driver.ErrBadConn)
			}
		}()
		if err = v.begin(ctx); err != nil {
			err = translate(v.path, err)
			again = true
			return err
		}
		ran = true
		if err = read(context.WithValue(ctx, viewKey{s: s}, v)); err != nil {
			err = translate(v.path, err)
			return err
		}
		held = v.holds(ctx)
		return nil
	})
	if !entered {
		return false, false, pinned, true, translate(v.path, failed)
	}
	return ran, held, pinned, again, err
}

// errViewEnded is returned when a statement executes on a OneRead view after OneRead has returned and released its reader.
var errViewEnded = errors.New("statement executed after its OneRead snapshot ended; retry the read")

// viewKey keys the active OneRead view per store instance in context so nested OneRead calls on separate stores remain independent.
type viewKey struct{ s *store }

// viewIn returns the active OneRead view for s in ctx, or nil if none exists.
func viewIn(ctx context.Context, s *store) *readView {
	v, ok := ctx.Value(viewKey{s: s}).(*readView)
	if !ok {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ended {
		return nil
	}
	return v
}

// pinned returns the pinned read-transaction database for s in ctx under WAL mode while the view is active, or nil to use store readers.
func (s *store) pinned(ctx context.Context) *sql.DB {
	if v := viewIn(ctx, s); v != nil {
		return v.db
	}
	return nil
}

// readView tracks the consistent database state pinned or monitored by OneRead.
type readView struct {
	s    *store
	path string
	// Store reader pool when the view started (changed if the store reopens its database).
	reader *sql.DB
	// Under rollback mode: file header change counter at view start and whether reading the header succeeded.
	counter uint32
	known   bool
	// Under WAL mode: wrapper DB sharing the view's reader (nil under rollback mode) and data_version when the read transaction began.
	db    *sql.DB
	first int64

	// mu serializes access to the underlying reader, open statements/rows, and view teardown across handle calls.
	mu    sync.Mutex
	conn  readerConn
	rows  map[*viewRows]struct{}
	stmts map[*viewStmt]struct{}
	ended bool
}

// pin creates the wrapper *sql.DB bound to the view's reader.
func (v *readView) pin(conn readerConn) {
	v.conn, v.rows, v.stmts = conn, map[*viewRows]struct{}{}, map[*viewStmt]struct{}{}
	v.db = sql.OpenDB(viewConnector{v: v})
}

// begin starts the view's read transaction via a schema query, then captures the resulting connection data_version.
func (v *readView) begin(ctx context.Context) error {
	if _, err := v.db.ExecContext(ctx, `BEGIN`); err != nil {
		return err
	}
	var tables int64
	if err := v.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&tables); err != nil {
		return err
	}
	return v.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&v.first)
}

// holds reports whether the view remained consistent: data_version unchanged under WAL, change counter unchanged under rollback, and the
// store did not reopen its database.
func (v *readView) holds(ctx context.Context) bool {
	v.s.mu.Lock()
	same := v.s.reader == v.reader
	v.s.mu.Unlock()
	if !same {
		return false
	}
	if v.db == nil {
		after, still := changeCounter(v.path)
		return v.known && still && after == v.counter
	}
	var last int64
	return v.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&last) == nil && last == v.first
}

// close ends an unpinned rollback-mode view.
func (v *readView) close() {
	v.mu.Lock()
	v.ended = true
	v.mu.Unlock()
}

// end closes the view wrapper DB along with any leaked statements or rows so callers see errViewEnded, then rolls back the read
// transaction. Returns whether rollback succeeded so the reader can safely return to the pool.
func (v *readView) end(ctx context.Context) bool {
	v.db.Close()
	v.mu.Lock()
	defer v.mu.Unlock()
	for rows := range v.rows {
		rows.rows.Close()
		rows.closed = true
	}
	for stmt := range v.stmts {
		stmt.stmt.Close()
		stmt.closed = true
	}
	v.rows, v.stmts, v.ended = nil, nil, true
	_, err := v.conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`, nil)
	return err == nil
}

// track records open rows on the reader so view teardown can close any unclosed rows. Callers must lock mu.
func (v *readView) track(rows driver.Rows, err error) (driver.Rows, error) {
	if err != nil {
		return nil, err
	}
	kept := &viewRows{v: v, rows: rows}
	v.rows[kept] = struct{}{}
	return kept, nil
}

// viewConnector creates serialized handles over the view's single reader so concurrent nested queries inside the view share its read
// transaction safely.
type viewConnector struct{ v *readView }

func (c viewConnector) Connect(context.Context) (driver.Conn, error) {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return nil, errViewEnded
	}
	return &viewConn{v: c.v}, nil
}

func (c viewConnector) Driver() driver.Driver { return viewDriver(c) }

// viewDriver opens a handle on the view's reader regardless of DSN.
type viewDriver struct{ v *readView }

func (d viewDriver) Open(string) (driver.Conn, error) {
	return viewConnector(d).Connect(context.Background())
}

// viewConn is a handle to a view's reader. Closing it leaves the shared reader open because the view owns its lifetime.
type viewConn struct{ v *readView }

func (c *viewConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *viewConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return nil, errViewEnded
	}
	stmt, err := c.v.conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	prepared, ok := stmt.(readerStmt)
	if !ok {
		stmt.Close()
		return nil, fmt.Errorf("SQLite driver prepared a statement for %s missing required methods; cannot read the database. Reinstall icebath.", c.v.path)
	}
	kept := &viewStmt{v: c.v, stmt: prepared}
	c.v.stmts[kept] = struct{}{}
	return kept, nil
}

func (c *viewConn) Close() error { return nil }

func (c *viewConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx joins the view's existing read transaction; closing or committing this wrapper transaction is a no-op.
func (c *viewConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return nil, errViewEnded
	}
	return viewTx{}, nil
}

func (c *viewConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return nil, errViewEnded
	}
	return c.v.conn.ExecContext(ctx, query, args)
}

func (c *viewConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return nil, errViewEnded
	}
	return c.v.track(c.v.conn.QueryContext(ctx, query, args))
}

func (c *viewConn) Ping(ctx context.Context) error {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return errViewEnded
	}
	return c.v.conn.Ping(ctx)
}

// ResetSession prepares the handle for the next statement and drops it if the view has ended.
func (c *viewConn) ResetSession(context.Context) error {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return driver.ErrBadConn
	}
	return nil
}

// IsValid reports whether the handle can serve another statement while the view and its reader remain open.
func (c *viewConn) IsValid() bool {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	return !c.v.ended && c.v.conn.IsValid()
}

// viewTx represents a transaction wrapper inside a OneRead view, backed by the view's read transaction.
type viewTx struct{}

func (viewTx) Commit() error   { return nil }
func (viewTx) Rollback() error { return nil }

// viewStmt wraps a statement prepared on the view's reader.
type viewStmt struct {
	v      *readView
	stmt   readerStmt
	closed bool
}

func (s *viewStmt) Close() error {
	s.v.mu.Lock()
	defer s.v.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	delete(s.v.stmts, s)
	return s.stmt.Close()
}

func (s *viewStmt) NumInput() int {
	s.v.mu.Lock()
	defer s.v.mu.Unlock()
	if s.closed {
		return -1
	}
	return s.stmt.NumInput()
}

func (s *viewStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.v.mu.Lock()
	defer s.v.mu.Unlock()
	if s.closed {
		return nil, errViewEnded
	}
	return s.stmt.Exec(args)
}

func (s *viewStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.v.mu.Lock()
	defer s.v.mu.Unlock()
	if s.closed {
		return nil, errViewEnded
	}
	return s.stmt.ExecContext(ctx, args)
}

func (s *viewStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.v.mu.Lock()
	defer s.v.mu.Unlock()
	if s.closed {
		return nil, errViewEnded
	}
	return s.v.track(s.stmt.Query(args))
}

func (s *viewStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.v.mu.Lock()
	defer s.v.mu.Unlock()
	if s.closed {
		return nil, errViewEnded
	}
	return s.v.track(s.stmt.QueryContext(ctx, args))
}

// viewRows wraps query rows from the view's reader while preserving driver column type metadata.
type viewRows struct {
	v      *readView
	rows   driver.Rows
	closed bool
}

func (r *viewRows) Columns() []string {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if r.closed {
		return nil
	}
	return r.rows.Columns()
}

func (r *viewRows) Close() error {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	delete(r.v.rows, r)
	return r.rows.Close()
}

func (r *viewRows) Next(dest []driver.Value) error {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if r.closed {
		return errViewEnded
	}
	return r.rows.Next(dest)
}

func (r *viewRows) ColumnTypeDatabaseTypeName(index int) string {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if typed, ok := r.rows.(driver.RowsColumnTypeDatabaseTypeName); ok && !r.closed {
		return typed.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *viewRows) ColumnTypeLength(index int) (int64, bool) {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if typed, ok := r.rows.(driver.RowsColumnTypeLength); ok && !r.closed {
		return typed.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *viewRows) ColumnTypeNullable(index int) (bool, bool) {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if typed, ok := r.rows.(driver.RowsColumnTypeNullable); ok && !r.closed {
		return typed.ColumnTypeNullable(index)
	}
	return false, false
}

func (r *viewRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if typed, ok := r.rows.(driver.RowsColumnTypePrecisionScale); ok && !r.closed {
		return typed.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}

func (r *viewRows) ColumnTypeScanType(index int) reflect.Type {
	r.v.mu.Lock()
	defer r.v.mu.Unlock()
	if typed, ok := r.rows.(driver.RowsColumnTypeScanType); ok && !r.closed {
		return typed.ColumnTypeScanType(index)
	}
	return reflect.TypeFor[any]()
}
