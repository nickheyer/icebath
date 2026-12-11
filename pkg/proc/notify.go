package proc

import (
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Notify sends one sd_notify datagram when systemd configured NOTIFY_SOCKET for this process, returning whether it was sent. A failure
// never blocks or fails the caller.
func Notify(message string) bool {
	address := strings.TrimSpace(os.Getenv("NOTIFY_SOCKET"))
	if address == "" || message == "" {
		return false
	}
	return notify(address, message)
}

// ExtendStart asks systemd for d more start time, counted from now, while a Type=notify start is still progressing.
func ExtendStart(d time.Duration) bool {
	return d > 0 && Notify("EXTEND_TIMEOUT_USEC="+strconv.FormatInt(d.Microseconds(), 10))
}

// WatchdogInterval returns the watchdog interval systemd expects this process to feed, or false when no watchdog is configured for it.
func WatchdogInterval() (time.Duration, bool) {
	if strings.TrimSpace(os.Getenv("NOTIFY_SOCKET")) == "" {
		return 0, false
	}
	if pid := strings.TrimSpace(os.Getenv("WATCHDOG_PID")); pid != "" && pid != strconv.Itoa(os.Getpid()) {
		return 0, false
	}
	usec, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("WATCHDOG_USEC")), 64)
	if err != nil || math.IsInf(usec, 0) || math.IsNaN(usec) || usec <= 0 {
		return 0, false
	}
	return time.Duration(usec * float64(time.Microsecond)), true
}
