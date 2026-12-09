package launch

import (
	"context"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// startsFile is the ledger in the logs folder that keeps the times of the latest server starts, one Unix time in seconds per line
	startsFile = "server-starts.log"
	// startsKept is the minimum count of start times the ledger keeps. It keeps four times the restart limit when that is more
	startsKept = 40
	// stormStep is the backoff base. A start past the restart limit waits stormStep doubled once for each start over the limit, six
	// doublings at most
	stormStep = 5 * time.Second
	// stormCap caps the backoff wait
	stormCap = 300 * time.Second
)

// Storm counts this server start in server-starts.log in the logs folder. When more starts than the Server restart limit setting landed
// within the Restart window setting, it logs a warning, kicks the startup watchdog by the backoff so the wait does not look like a parked
// deadlock, and waits until the backoff passed or ctx ended. A limit of zero or less turns the check off and writes nothing. A ledger that
// cannot be read or written is logged at debug level and never stops the start
func (l *Launch) Storm(ctx context.Context) {
	limit := l.config.GetInt(launchconfig.RespawnStarts)
	if limit <= 0 {
		return
	}
	window := l.config.GetDuration(launchconfig.RespawnWindow)
	path := filepath.Join(l.config.Dir(), "logs", startsFile)
	count, err := started(path, limit, window, time.Now())
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The restart loop check could not update its ledger, so the server starts without it.")
		return
	}
	if count <= limit {
		return
	}
	wait := backoff(count, limit)
	log.Warn().Msgf("icebath server started %d times in %.0f seconds, so it waits %.0f seconds before it serves to break the restart loop.",
		count, window.Seconds(), wait.Seconds())
	StartupOf(ctx).Kick(wait)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// started adds a start at now to the ledger at path under the ledger lock. It returns how many ledger starts lie within the window before
// now and counts the new start too. A start later than now counts as within the window. The ledger keeps the latest
// max(limit*4, startsKept) start times. A line that is not a finite number is dropped, and a byte order mark at the start is ignored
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

// backoff returns the wait for a start that is the count-th within the window when the restart limit allows limit starts: stormStep
// doubled once for each start past the limit, six doublings at most, and never more than stormCap
func backoff(count, limit int) time.Duration {
	return min(stormStep<<min(max(count-limit, 0), 6), stormCap)
}
