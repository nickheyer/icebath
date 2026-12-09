package sessions

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// meta returns the value of a state_meta key, and false when the key is absent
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

// querier runs statements on the database or in a transaction
type querier = sqlitex.Querier

// now returns the current time in seconds since the epoch, which is how the store keeps times
func now() float64 {
	return seconds(time.Now())
}

// seconds returns the time in seconds since the epoch. The whole seconds and the nanoseconds are added as two floats, so the one rounding
// of the sum lands on the float nearest the time, and fromSeconds of the answer gives back that time for every float the column holds
func seconds(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// fromSeconds returns the time of a number of seconds since the epoch, its fraction rounded to the nearest nanosecond, so seconds of the
// answer is the number again
func fromSeconds(value float64) time.Time {
	whole, fraction := math.Modf(value)
	return time.Unix(int64(whole), int64(math.Round(fraction*1e9)))
}

func timestampOf(t time.Time) *timestamppb.Timestamp {
	return timestamppb.New(t)
}
