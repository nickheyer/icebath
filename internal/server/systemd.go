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

	"github.com/nickheyer/icebath/v2/internal/launch"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// bootStep is how often a server still starting asks systemd for more start time, and the margin each request adds.
const bootStep = 30 * time.Second

// booting extends systemd's start deadline while a Type=notify start is still progressing, until the server reports ready or closes.
// It extends only while icebath's own startup watchdog is on, because that watchdog ends a start that stops progressing; without it
// systemd's own start timeout stays the bound.
type booting struct {
	stop chan struct{}
	once sync.Once
}

// startBoot begins extending the start deadline when systemd waits for this process to report ready.
func (s *Server) startBoot() *booting {
	b := &booting{stop: make(chan struct{})}
	if strings.TrimSpace(os.Getenv("NOTIFY_SOCKET")) == "" {
		b.once.Do(func() { close(b.stop) })
		return b
	}
	go func() {
		tick := time.NewTicker(bootStep)
		defer tick.Stop()
		for {
			if s.startupWatched() {
				proc.ExtendStart(2 * bootStep)
			}
			select {
			case <-b.stop:
				return
			case <-tick.C:
			}
		}
	}()
	return b
}

// end stops extending the start deadline.
func (b *booting) end() {
	if b != nil {
		b.once.Do(func() { close(b.stop) })
	}
}

// startupWatched reports whether icebath's startup watchdog guards this start.
func (s *Server) startupWatched() bool {
	if launch.StartupDisabled() {
		return false
	}
	_, told := os.LookupEnv("ICEBATH_STARTUP_WATCHDOG")
	return told || s.config.GetBool(launchconfig.StartupWatchdog)
}

// notifyReady tells systemd the server is serving and feeds its watchdog until ctx ends, then reports stopping once.
func (s *Server) notifyReady(ctx context.Context, address net.Addr) {
	s.boot.end()
	interval, watched := proc.WatchdogInterval()
	ready := "READY=1\nSTATUS=icebath serving at " + address.String()
	if watched && !s.config.GetBool(serverconfig.ServiceWatchdog) {
		// Leaving WatchdogSec armed without a feed would restart a healthy server.
		ready += "\nWATCHDOG_USEC=0"
		watched = false
	}
	if !proc.Notify(ready) {
		return
	}
	if watched {
		go s.feed(ctx, interval, probeAddress(address))
	}
	context.AfterFunc(ctx, func() { proc.Notify("STOPPING=1") })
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
