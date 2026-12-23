package sessions

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// meta returns the state_meta value for key, or false if unset.
func meta(ctx context.Context, q querier, key string) (string, bool, error) {
	var value sql.NullString
	err := q.QueryRowContext(ctx, `SELECT value FROM state_meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value.String, value.Valid, err
}

func setMeta(ctx context.Context, q querier, key, value string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// querier executes SQL statements against a database or transaction.
type querier = sqlitex.Querier

// now returns the current Unix timestamp in seconds with sub-second precision.
func now() float64 {
	return seconds(time.Now())
}

// seconds converts t to float64 Unix seconds so round-trips through fromSeconds remain exact.
func seconds(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// fromSeconds converts float64 Unix seconds to time.Time, rounding the fractional part to the nearest nanosecond.
func fromSeconds(value float64) time.Time {
	whole, fraction := math.Modf(value)
	return time.Unix(int64(whole), int64(math.Round(fraction*1e9)))
}

func timestampOf(t time.Time) *timestamppb.Timestamp {
	return timestamppb.New(t)
}
