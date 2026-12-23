package diagnostics

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Headroom a stop timeout needs past the run drain for the teardown after it, and the least stop timeout worth asking for
	stopHeadroom = 30 * time.Second
	stopFloor    = 60 * time.Second
)

// Alignment is systemd's stop timeout for this process's unit against the time a stop needs.
type Alignment struct {
	Unit string
	// TimeoutStopSec of the unit, and the time it must cover
	Timeout, Needed time.Duration
	// True when systemd would kill the process mid-drain, or before the shutdown watchdog could record why a stop hung
	Short bool
}

// Needed returns how long a stop timeout must allow: the time scheduled jobs and API runs get to finish with its reserve, then the run
// drain, plus headroom for the teardown after it, at least stopFloor, and no less than the shutdown watchdog's backstop so a hung stop
// ends with the watchdog's dump and exit record rather than a kill.
func (d *Diagnostics) Needed() time.Duration {
	drain := max(d.config.GetDuration(runnerconfig.Drain), 0)
	finish := time.Duration(0)
	if floor := d.config.GetDuration(runnerconfig.FinishFloor); floor > 0 {
		finish = floor + runnerconfig.FinishReserve
	}
	return max(stopFloor, finish+drain+stopHeadroom, d.Backstop())
}

// aligned checks the systemd stop timeout in the background and warns when it is shorter than a stop needs.
func (d *Diagnostics) aligned() {
	d.spawn(func(context.Context) {
		if a, ok := d.Alignment(); ok && a.Short {
			log.Warn().Str("unit", a.Unit).Str("timeout_stop", strs.Rounded(a.Timeout)).Str("needed", strs.Rounded(a.Needed)).
				Msg("The systemd stop timeout is shorter than an icebath stop needs, so systemd may kill icebath mid-shutdown before " +
					"it records why. Raise TimeoutStopSec in the unit file, or lower /settings " + diagnosticsconfig.ShutdownGrace + ".")
		}
	})
}

// systemdUnits maps systemd time units to their length, using systemd's fixed month and year constants.
var systemdUnits = sync.OnceValue(func() map[string]time.Duration {
	return map[string]time.Duration{"us": time.Microsecond, "usec": time.Microsecond, "ms": time.Millisecond,
		"msec": time.Millisecond, "s": time.Second, "sec": time.Second, "min": time.Minute, "m": time.Minute, "h": time.Hour,
		"hr": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour, "month": 2629800 * time.Second, "y": 31557600 * time.Second}
})

// SystemdDuration parses a systemd time span such as "1min 30s" or "90s"; a bare number is seconds. It returns false for anything else
// and for a span that is not positive.
func SystemdDuration(raw string) (time.Duration, bool) {
	var total float64
	digits, word := "", ""
	flush := func() bool {
		if digits == "" {
			return false
		}
		size := time.Second
		if word != "" {
			found, ok := systemdUnits()[strings.ToLower(word)]
			if !ok {
				return false
			}
			size = found
		}
		n, err := strconv.ParseFloat(digits, 64)
		if err != nil {
			return false
		}
		total += n * float64(size)
		digits, word = "", ""
		return true
	}
	for _, r := range raw + " " {
		switch {
		case unicode.IsDigit(r) || r == '.':
			if word != "" && !flush() {
				return 0, false
			}
			digits += string(r)
		case unicode.IsLetter(r):
			word += string(r)
		case digits != "" && !flush():
			return 0, false
		}
	}
	if total <= 0 || total > math.MaxInt64 {
		return 0, false
	}
	return time.Duration(total), true
}
