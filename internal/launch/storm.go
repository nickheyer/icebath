package launch

import (
	"context"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// startsFile stores recent server start Unix timestamps, one per line.
	startsFile = "server-starts.log"
	// startsKept is the minimum number of start timestamps retained in startsFile.
	startsKept = 40
	// stormStep is the base backoff duration after exceeding the restart limit.
	stormStep = 5 * time.Second
	// stormCap is the maximum backoff wait.
	stormCap = 300 * time.Second
)

// Storm records this server start and waits with exponential backoff if recent starts exceed the configured restart limit.
func (l *Launch) Storm(ctx context.Context) {
	limit := l.config.GetInt(launchconfig.RespawnStarts)
	if limit <= 0 {
		return
	}
	window := l.config.GetDuration(launchconfig.RespawnWindow)
	path := filepath.Join(l.config.Dir(), "logs", startsFile)
	count, err := started(path, limit, window, time.Now())
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to update restart-loop ledger; starting without backoff.")
		return
	}
	if count <= limit {
		return
	}
	wait := backoff(count, limit)
	log.Warn().Msgf("icebath server started %d times in %.0fs; waiting %.0fs before serving to break the restart loop.",
		count, window.Seconds(), wait.Seconds())
	StartupOf(ctx).Kick(wait)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// started records now in the ledger at path under a file lock and returns how many timestamps fall within window.
func started(path string, limit int, window time.Duration, now time.Time) (int, error) {
	at := float64(now.Unix()) + float64(now.Nanosecond())/float64(time.Second)
	recent := 0
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		var stamps []float64
		for line := range strings.Lines(strings.TrimPrefix(string(old), string(rune(0xfeff)))) {
			stamp, err := strconv.ParseFloat(strings.TrimSpace(line), 64)
			if err == nil && !math.IsInf(stamp, 0) && !math.IsNaN(stamp) {
				stamps = append(stamps, stamp)
			}
		}
		stamps = append(stamps, at)
		recent = 0
		for _, stamp := range stamps {
			if at-stamp <= window.Seconds() {
				recent++
			}
		}
		stamps = stamps[max(len(stamps)-max(limit*4, startsKept), 0):]
		var b strings.Builder
		for _, stamp := range stamps {
			b.WriteString(strconv.FormatFloat(stamp, 'f', -1, 64))
			b.WriteByte('\n')
		}
		return []byte(b.String()), nil
	})
	return recent, err
}

// backoff computes the exponential backoff for count starts when the limit is limit, capped at stormCap.
func backoff(count, limit int) time.Duration {
	return min(stormStep<<min(max(count-limit, 0), 6), stormCap)
}
