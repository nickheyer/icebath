package sqlitex

import (
	"context"
	"database/sql"
	"fmt"
	"math"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Untrusted opens the SQLite database at path for reading untrusted files. It returns a single restricted connection
// and a cleanup function that closes both the connection and the underlying pool.
//
// The file is opened read-only and immutable so no sidecar files or locks are created beside it. SQLITE_LIMIT_LENGTH
// caps any value read or computed to most bytes (stopping generated columns from allocating gigabytes), trusted_schema
// is disabled so schemas can only invoke safe built-in functions, and query_only prevents any write statements.
// Because these settings are per-connection, callers must run all queries on the returned *sql.Conn.
func Untrusted(ctx context.Context, path string, most int) (*sql.Conn, func(), error) {
	if most <= 0 {
		return nil, nil, fmt.Errorf("SQLite value length limit must be positive (got %d).", most)
	}
	if most > math.MaxInt32 {
		most = math.MaxInt32
	}
	uri, err := URI(path, "mode=ro&immutable=1")
	if err != nil {
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	done := func() {
		conn.Close()
		db.Close()
	}
	if _, err := sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_LENGTH, most); err != nil {
		done()
		return nil, nil, err
	}
	for _, pragma := range []string{"PRAGMA trusted_schema=OFF", "PRAGMA query_only=1"} {
		if _, err := conn.ExecContext(ctx, pragma); err != nil {
			done()
			return nil, nil, err
		}
	}
	return conn, done, nil
}
