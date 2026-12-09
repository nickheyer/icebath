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

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
)

// The reads of sessions.Probes that run the caller's function while they last: the scans of the whole store that hand over each row they
// find, and OneRead, which holds one state of the store across every read the caller's function makes. Each takes a reader while it holds
// the gate and lets the gate go before the caller's function runs, so a write that function makes never waits for the read and a task that
// closes or rewrites the file never waits for that function. A reader taken that way stays usable until it goes back to the pool, also
// when the store closes its readers meanwhile, and the pool closes it then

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

// sinceClause returns the condition that keeps the rows stored at the time or after it, and its argument. A zero time keeps every row
func sinceClause(since time.Time) (string, []any) {
	if since.IsZero() {
		return "", nil
	}
	return ` AND timestamp >= ?`, []any{seconds(since)}
}

// stream runs the query on one reader and scans each row it finds into dest, then calls deliver, until the rows end or deliver fails. A
// failure of deliver ends the read and comes back as deliver gave it. A disk I/O error met before any row reached deliver runs the query
// again, up to readRetries times, each after readBackoff, as readRetrying does; once a row reached deliver the failure comes back, so no
// row reaches deliver twice. LIKE in SQLite matches letters in any ASCII case, which is the case rule of the scans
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

// streamOnce is one try of stream. It reports whether a row reached deliver, the failure of deliver, and whether a disk I/O error may be
// tried again, which an error of the open of the database itself may not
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

// waitRead waits readBackoff before a read is tried again, and returns the error of the context when it ends first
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

// OneRead runs read over one view of the store, the way upstream's read_snapshot does. Under a write-ahead log the view is one read
// transaction on one reader, and read carries it in its context: every store read made through that context runs in that transaction, as
// read hands it out in place of the readers, and a nested OneRead reuses it. A write never waits for that transaction, and the view holds
// unless the transaction ended before read did and a write landed after that end. Under a rollback journal a read transaction held that
// long would keep every write waiting, and a write made inside read would wait for it, so nothing is pinned: each read is its own, and
// the view holds when the change counter in the file header did not move while read ran. A view never holds once the store opened its
// file again meanwhile. A disk I/O error met while the view starts, before read runs, starts it again as readRetrying does; read itself
// runs once. Pinned tells the two views apart, and a nested OneRead answers the pinned of the view it reuses. A nil read reads nothing
// over a view of its own
func (s *store) OneRead(ctx context.Context, read func(ctx context.Context) error) (bool, bool, error) {
	if read == nil {
		read = func(context.Context) error { return nil }
	}
	if v := viewIn(ctx, s); v != nil {
		if err := read(ctx); err != nil {
			return false, v.db != nil, err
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

// oneRead is one try of OneRead. It reports whether read ran, whether the view held, whether the view was one read transaction, and
// whether a failure before read ran may be tried again, which a failure of the open of the database itself may not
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
			return true, false, false, false, err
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
			err = fmt.Errorf("The SQLite driver handed over a reader of the session database at %s without the methods a reader needs, so "+
				"icebath can't read the database. Reinstall icebath.", v.path)
			return err
		}
		v.pin(base)
		// A reader whose transaction could not be rolled back never goes back to the pool, so no later read sees this view's state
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

// errViewEnded is what a statement of a view of OneRead gets once OneRead returned, because the reader of the view went back to the pool
var errViewEnded = errors.New("The read this statement was part of has ended, so the statement did not run. Read again.")

// viewKey is the key under which a context carries the view that OneRead holds of the store, one key for each store, so a OneRead of one
// store inside a OneRead of another leaves the view of the other in the context
type viewKey struct{ s *store }

// viewIn returns the view of the store that the context carries while that view lasts, nil otherwise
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

// pinned returns the database that a read made through the context reads in place of the readers: the one read transaction of the view
// OneRead holds under a write-ahead log, while that view lasts. It returns nil otherwise, and the read takes the store's readers
func (s *store) pinned(ctx context.Context) *sql.DB {
	if v := viewIn(ctx, s); v != nil {
		return v.db
	}
	return nil
}

// readView is the one state of the store that OneRead holds
type readView struct {
	s    *store
	path string
	// reader is the store's reader pool when the view began, which a store that opened its file again since no longer has
	reader *sql.DB
	// Under a rollback journal: the change counter in the file header when the view began, and whether the header could be read
	counter uint32
	known   bool
	// Under a write-ahead log: the database whose every connection is a handle on the reader of the view, nil under a rollback journal,
	// and the data version of the reader when its read transaction began
	db    *sql.DB
	first int64

	// mu guards the reader and what is open on it, and the end of the view. Each call of a handle holds it, so the handles take turns
	mu    sync.Mutex
	conn  readerConn
	rows  map[*viewRows]struct{}
	stmts map[*viewStmt]struct{}
	ended bool
}

// pin makes the database of the view over the reader
func (v *readView) pin(conn readerConn) {
	v.conn, v.rows, v.stmts = conn, map[*viewRows]struct{}{}, map[*viewStmt]struct{}{}
	v.db = sql.OpenDB(viewConnector{v: v})
}

// begin starts the read transaction of the view. The first read of the schema starts it, so the data version read next is the one it sees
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

// holds reports whether every read of the view saw one state of the store so far. A pinned view holds while its reader keeps the data
// version it began with, which it keeps while its read transaction lasts, and a view under a rollback journal holds while the change
// counter in the file header stays where it was. Neither holds once the store opened its file again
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

// close ends a view under a rollback journal, which holds nothing
func (v *readView) close() {
	v.mu.Lock()
	v.ended = true
	v.mu.Unlock()
}

// end ends a pinned view: it closes the database of the view and every statement and every rows still open on the reader, so a handle a
// caller kept gets errViewEnded and never touches the reader again, then rolls the read transaction back. It reports whether the rollback
// went through, which tells the reader holds no transaction and may go back to the pool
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

// track keeps the rows a query on the reader opened, so the end of the view closes them when the caller did not. The caller holds mu
func (v *readView) track(rows driver.Rows, err error) (driver.Rows, error) {
	if err != nil {
		return nil, err
	}
	kept := &viewRows{v: v, rows: rows}
	v.rows[kept] = struct{}{}
	return kept, nil
}

// viewConnector opens the connections of the database of a view, each a handle on the one reader of the view, so every statement of the
// view runs in its read transaction. database/sql keeps a connection for as long as the rows of its query are open, so a read that queries
// again while it walks rows gets a handle of its own, and the handles take turns on the reader one call at a time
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

// viewDriver opens a handle on the reader of a view, whatever the name it is given
type viewDriver struct{ v *readView }

func (d viewDriver) Open(string) (driver.Conn, error) {
	return viewConnector(d).Connect(context.Background())
}

// viewConn is one handle on the reader of a view. Closing it leaves the reader open, since the view owns the reader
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
		return nil, fmt.Errorf("The SQLite driver prepared a statement on the session database at %s without the methods a reader needs, "+
			"so icebath can't read the database. Reinstall icebath.", c.v.path)
	}
	kept := &viewStmt{v: c.v, stmt: prepared}
	c.v.stmts[kept] = struct{}{}
	return kept, nil
}

func (c *viewConn) Close() error { return nil }

func (c *viewConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx joins the read transaction of the view, which outlasts the transaction begun here, so its end changes nothing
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

// ResetSession readies the handle for its next statement, and drops it once the view ended
func (c *viewConn) ResetSession(context.Context) error {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	if c.v.ended {
		return driver.ErrBadConn
	}
	return nil
}

// IsValid reports whether the handle may serve another statement: the view lasts and its reader is still usable
func (c *viewConn) IsValid() bool {
	c.v.mu.Lock()
	defer c.v.mu.Unlock()
	return !c.v.ended && c.v.conn.IsValid()
}

// viewTx is a transaction begun inside a view, which the read transaction of the view stands for
type viewTx struct{}

func (viewTx) Commit() error   { return nil }
func (viewTx) Rollback() error { return nil }

// viewStmt is a statement prepared on the reader of a view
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

// viewRows is the result of a query on the reader of a view. The column types of the driver come through as the driver gives them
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
