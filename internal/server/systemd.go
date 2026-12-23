package server

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/launch"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// bootStep is how often a server still starting asks systemd for more start time, and the margin each request adds.
const bootStep = 30 * time.Second

// booting extends systemd's start deadline while a Type=notify start is still progressing, until the server reports ready, the context
// the start runs under ends or the server closes. It extends only while icebath's own startup watchdog is on, because that watchdog ends
// a start that stops progressing. Without it systemd's own start timeout stays the bound.
type booting struct {
	mu sync.Mutex
	// Ends the requests, nil until Boot starts them
	stop context.CancelFunc
	// Set once the server reported ready or closed, so Boot starts nothing after it
	over bool
	work sync.WaitGroup
}

// Boot begins asking systemd for more start time when systemd waits for this server to report ready. A server calls it as its start
// begins, before its profile loads: loading, the container hand-over and the restart-loop backoff can outlast systemd's default start
// timeout while the startup watchdog still lets the start go on. The requests end when the server reports ready, when ctx ends or at
// Close, which waits for them. A process that never serves never calls it, and a server Embed marked asks nothing: the service manager
// that started its program is that program's.
func (s *Server) Boot(ctx context.Context) {
	if s.Embedded() || strings.TrimSpace(os.Getenv("NOTIFY_SOCKET")) == "" {
		return
	}
	b := &s.boot
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over || b.stop != nil {
		return
	}
	ctx, b.stop = context.WithCancel(ctx)
	b.work.Go(func() {
		tick := time.NewTicker(bootStep)
		defer tick.Stop()
		for {
			if s.startupWatched() {
				proc.ExtendStart(2 * bootStep)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

// end stops the start time requests for good and waits for the one under way to finish.
func (b *booting) end() {
	b.mu.Lock()
	b.over = true
	stop := b.stop
	b.mu.Unlock()
	if stop != nil {
		stop()
	}
	b.work.Wait()
}

// startupWatched reports whether icebath's startup watchdog guards this start.
func (s *Server) startupWatched() bool {
	if launch.StartupDisabled() {
		return false
	}
	_, told := os.LookupEnv("ICEBATH_STARTUP_WATCHDOG")
	return told || s.config.GetBool(launchconfig.StartupWatchdog)
}

// notifyReady tells systemd the server is serving, feeds its watchdog until ctx ends and reports stopping once ctx ends. The returned
// function, which Serve runs as it returns, ends the feed, reports stopping when ctx has not ended yet and waits for both, so neither
// outlives Serve. Serve never calls it for a server Embed marked.
func (s *Server) notifyReady(ctx context.Context, address net.Addr) (stop func()) {
	s.boot.end()
	interval, watched := proc.WatchdogInterval()
	ready := "READY=1\nSTATUS=icebath serving at " + address.String()
	if watched && !s.config.GetBool(serverconfig.ServiceWatchdog) {
		// Leaving WatchdogSec armed without a feed would restart a healthy server.
		ready += "\nWATCHDOG_USEC=0"
		watched = false
	}
	if !proc.Notify(ready) {
		return func() {}
	}
	unfed := func() {}
	if watched {
		fed, unfeed := context.WithCancel(ctx)
		var feeding sync.WaitGroup
		feeding.Go(func() { s.feed(fed, interval, probeAddress(address)) })
		unfed = func() {
			unfeed()
			feeding.Wait()
		}
	}
	stopping := whenDone(ctx, func() { proc.Notify("STOPPING=1") })
	return func() {
		unfed()
		stopping()
	}
}

// feed sends WATCHDOG=1 at half the interval while each tick wakes on time and the server answers its own liveness probe. A late tick
// or an unanswered probe marks the server unhealthy for good, so systemd restarts it once the interval passes.
func (s *Server) feed(ctx context.Context, interval time.Duration, address string) {
	cadence := max(interval/2, 10*time.Millisecond)
	tolerance := max(interval/4, 100*time.Millisecond)
	client := &http.Client{Timeout: tolerance, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	timer := time.NewTimer(cadence)
	defer timer.Stop()
	due := time.Now().Add(cadence)
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		now := time.Now()
		if late := now.Sub(due); late > tolerance || !s.answering(ctx, client, address) {
			if ctx.Err() == nil {
				log.Warn().Dur("late", max(late, 0)).Msg("The server stopped making progress, so systemd's watchdog is no longer fed")
				proc.Notify("STATUS=watchdog unhealthy: the server stopped making progress")
			}
			return
		}
		proc.Notify("WATCHDOG=1")
		if due = due.Add(cadence); due.Before(now) {
			due = now.Add(cadence)
		}
		timer.Reset(time.Until(due))
	}
}

// answering reports whether the server answers its liveness endpoint within the client's timeout.
func (s *Server) answering(ctx context.Context, client *http.Client, address string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://"+address+LivePath, nil)
	if err != nil {
		return false
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}

// probeAddress returns a dialable form of a listening address, using loopback for an unspecified host.
func probeAddress(address net.Addr) string {
	host, port, err := net.SplitHostPort(address.String())
	if err != nil {
		return address.String()
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		if ip != nil && ip.To4() == nil {
			host = "::1"
		} else {
			host = "127.0.0.1"
		}
	}
	return net.JoinHostPort(host, port)
}
