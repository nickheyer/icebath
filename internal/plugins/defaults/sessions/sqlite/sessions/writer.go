package sessions

import (
	"database/sql/driver"
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
)

// SQL function the triggers of the changes table call for the key of the process that writes
const writerFunction = "icebath_writer"

// Key of this process among the processes of the settings folder, which every change it writes is noted with
var writerKey atomic.Pointer[string]

// Notes the key of this process for the changes it writes
func setWriter(key string) {
	writerKey.Store(&key)
}

// Key of this process, empty while it has none
func writer() string {
	if key := writerKey.Load(); key != nil {
		return *key
	}
	return ""
}

// Makes every SQL function of the store known to the driver, before it opens a connection whose views, triggers and reads call them
func registerFunctions() error {
	if err := registerBigrams(); err != nil {
		return err
	}
	if err := registerTimeline(); err != nil {
		return err
	}
	return registerWriter()
}

// The SQL function of the changes table, made known to the driver once before the store opens a connection
var registerWriter = sync.OnceValue(func() error {
	return sqlite.RegisterScalarFunction(writerFunction, 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		return writer(), nil
	})
})
