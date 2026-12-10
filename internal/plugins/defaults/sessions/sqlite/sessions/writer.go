package sessions

import (
	"database/sql/driver"
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
)

// SQLite scalar function name used by triggers on the changes table to tag the current writer process.
const writerFunction = "icebath_writer"

// Unique key identifying this process within the shared settings directory.
var writerKey atomic.Pointer[string]

// setWriter records the active process key for subsequent SQLite change triggers.
func setWriter(key string) {
	writerKey.Store(&key)
}

// writer returns the active process key, or an empty string if unset.
func writer() string {
	if key := writerKey.Load(); key != nil {
		return *key
	}
	return ""
}

// registerFunctions registers all custom SQLite scalar functions required by views, triggers, and queries.
func registerFunctions() error {
	if err := registerBigrams(); err != nil {
		return err
	}
	if err := registerTimeline(); err != nil {
		return err
	}
	return registerWriter()
}

// registerWriter registers writerFunction once with the modernc SQLite driver.
var registerWriter = sync.OnceValue(func() error {
	return sqlite.RegisterScalarFunction(writerFunction, 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		return writer(), nil
	})
})
