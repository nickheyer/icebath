package gateway

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// sleepLook is how often the idle watcher looks at what is going on; work, messages and clients report no change of their own.
	sleepLook = 30 * time.Second
	// sleepSettle is how long after start the idle watcher waits before its first look.
	sleepSettle = 30 * time.Second
	// suspendWait bounds the suspend request, long enough for the host to answer and within the connector's redial hold.
	suspendWait = 40 * time.Second
	// suspendCooldown is the least wait after a quiesce, so messages a wake delivers land before the next idle reading.
	suspendCooldown = time.Minute
	// suspendRetry is the wait after a suspend request that got no usable answer.
	suspendRetry = time.Minute
	// suspendJitter spreads the wait after a refusal by a tenth either way.
	suspendJitter = 0.1
	// flySocket is the local Fly Machines API socket, through which a machine on Fly suspends itself; the socket is the credential.
	flySocket = "/.fly/api"
	// flyWait bounds the self-suspend request on the local socket.
	flyWait = 10 * time.Second
	// flyFreeze is how long the held redials stay held after Fly accepted a suspend: Fly answers seconds before the machine freezes, and
	// a redial in that gap would make the connector deliver to a machine about to stop. flyFreezeTick slices the wait on the wall clock,
	// which keeps running while the machine is frozen, so the wait costs nothing after a wake.
	flyFreeze     = 15 * time.Second
	flyFreezeTick = 250 * time.Millisecond
)

// suspendBackoff is the wait after each refusal in a row, the last repeating.
var suspendBackoff = [...]time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute}

// Woken is implemented by a Dormant connection that tells whether anything wakes this machine when a message waits for it while it
// sleeps, such as a wake address its connector visits. A connection nothing wakes the machine for would hold its messages for a machine
// that may never wake, so the machine stays awake instead.
type Woken interface {
	Wakes() bool
}

// Goodbyer is the status reporter's part in a suspend: Goodbye starts the goodbye report just before the suspend request, and Awake ends
// its quiet minute when the suspend was not accepted.
type Goodbyer interface {
	Goodbye()
	Awake()
}

// Sleep is what the idle watcher needs from the rest of icebath. Any field may be nil.
type Sleep struct {
	// Busy reports the work in progress that keeps the server up: replies, runs, background work, chat input not yet taken.
	Busy func() string
	// Clients reports how many clients are attached to the server and when one was last active.
	Clients func() (attached int, last time.Time)
	// Attaching reports whether a ticket was minted and not yet redeemed, or redeemed within TicketLife while its client finishes
	// attaching, so its first connection does not find the server gone.
	Attaching func() bool
	// Goodbye is the status reporter told before a suspend.
	Goodbye Goodbyer
	// End ends this process for the reason given.
	End func(why string)
}

// sleepState holds the idle watcher's hand-overs and the suspend backoff, guarded by lifecycle.mu.
type sleepState struct {
	hands Sleep
	// armed is set once Sleeping handed the watcher over, which only the long-lived server process does.
	armed bool
	// Refusals in a row, and when the next suspend may be asked for.
	refusals int
	until    time.Time
	// Each set once its reason to stay awake was logged, and cleared when the reason goes away.
	direct, unwoken, lever, malformed bool
	// When work was last seen active (initialized when Sleeping arms), and when the server was first seen idle for an idle exit.
	lastBusy  time.Time
	idleSince time.Time
	idleLooks int
	// due reports the work a profile starts on its own soon, such as an active loop or a task due on a board, empty when none (Dutying).
	due func(ctx context.Context, cfg *config.Config) (string, error)
}

// Dutying hands over what reports the work a profile's background services start on their own, such as active loops and heartbeats
// or tasks due on a board, so an idle exit never ends a server that would have started it.
func (g *Gateway) Dutying(due func(ctx context.Context, cfg *config.Config) (string, error)) {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	g.lifecycle.sleep.due = due
}

// Sleeping hands over what the idle watcher needs and arms it. Only the long-lived server process calls it: a window's built-in server
// lives as long as its window and never suspends the machine or exits on its own.
func (g *Gateway) Sleeping(hands Sleep) {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	now := time.Now()
	g.lifecycle.sleep.hands, g.lifecycle.sleep.armed = hands, true
	g.lifecycle.sleep.lastBusy, g.lifecycle.sleep.idleSince, g.lifecycle.sleep.idleLooks = now, time.Time{}, 0
}

// sleepArmed reports whether the idle watcher was handed over.
func (g *Gateway) sleepArmed() bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.sleep.armed
}

// Sleeper is the runner service that asks the host to suspend this machine, or ends a server started by hand, once nothing has
// happened for the time the settings give.
type Sleeper struct {
	Gateway *Gateway
}

func (Sleeper) Sources() []runner.Source { return nil }

func (Sleeper) Service() runner.Service {
	return runner.Service{Name: "idle-sleep", Title: "Idle sleep", About: "Suspends the machine or ends a server started by hand when " +
		"nothing happens"}
}

// Start runs the idle watcher until ctx ends.
func (s Sleeper) Start(ctx context.Context, _ *runner.Runner) error {
	timer := time.NewTimer(sleepSettle)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if s.Gateway.sleepArmed() && !s.Gateway.suspending(ctx) {
			s.Gateway.idleExit()
		}
		timer.Reset(sleepLook)
	}
}

// active reports work or attached clients keeping the server busy right now, or empty when nothing is active.
func (g *Gateway) active() string {
	g.lifecycle.mu.Lock()
	hands := g.lifecycle.sleep.hands
	g.lifecycle.mu.Unlock()
	if hands.Busy != nil {
		if why := hands.Busy(); why != "" {
			g.lifecycle.mu.Lock()
			g.lifecycle.sleep.lastBusy = time.Now()
			g.lifecycle.mu.Unlock()
			return why
		}
	}
	if hands.Clients != nil {
		if attached, _ := hands.Clients(); attached > 0 {
			return strs.Count(attached, "client") + " attached"
		}
	}
	if hands.Attaching != nil && hands.Attaching() {
		return "a client is attaching"
	}
	return ""
}

// recent reports client, chat, or background activity within window, or empty when nothing was active that recently.
func (g *Gateway) recent(window time.Duration) string {
	if window <= 0 {
		return ""
	}
	g.lifecycle.mu.Lock()
	hands := g.lifecycle.sleep.hands
	lastBusy := g.lifecycle.sleep.lastBusy
	g.lifecycle.mu.Unlock()
	if hands.Clients != nil {
		if _, last := hands.Clients(); !last.IsZero() && time.Since(last) < window {
			return "a client was active " + strs.Rounded(time.Since(last)) + " ago"
		}
	}
	if heard := g.lastHeard(); !heard.IsZero() && time.Since(heard) < window {
		return "a message arrived " + strs.Rounded(time.Since(heard)) + " ago"
	}
	if !lastBusy.IsZero() && time.Since(lastBusy) < window {
		return "recent work"
	}
	return ""
}

// lastHeard returns when a chat last brought a message or reply activity here, zero when none did.
func (g *Gateway) lastHeard() time.Time {
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	var newest time.Time
	for _, r := range routes {
		r.mu.Lock()
		if r.Updated.After(newest) {
			newest = r.Updated
		}
		if r.busy {
			newest = time.Now()
		}
		r.mu.Unlock()
	}
	return newest
}

// suspendURL returns the configured suspend address, or empty when none is set or it is not an absolute https address (logged once).
func (g *Gateway) suspendURL() string {
	raw := strings.TrimSpace(g.config.GetString(gatewayconfig.SuspendURL))
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	ok := err == nil && parsed.Scheme == "https" && parsed.Host != ""
	g.lifecycle.mu.Lock()
	told := g.lifecycle.sleep.malformed
	g.lifecycle.sleep.malformed = !ok
	g.lifecycle.mu.Unlock()
	if !ok {
		if !told {
			log.Warn().Msg("The suspend address is not an absolute https address, so icebath does not suspend this machine. Fix Suspend " +
				"address in /settings.")
		}
		return ""
	}
	return raw
}

// suspending runs one look of the idle self-suspend and reports whether suspending is turned on, in which case the idle exit does not
// run. When the server has been idle long enough it quiets the chat connections that can hold their messages (the redial is held first,
// then each goes dormant), looks again, tells the status reporter goodbye and asks the host to suspend this machine. Anything that does
// not go to plan leaves the machine awake: the connections redial and the request is asked again later.
func (g *Gateway) suspending(ctx context.Context) bool {
	if !g.config.GetBool(gatewayconfig.Suspend) {
		return false
	}
	// A machine that can suspend itself does so; elsewhere the host suspends it when asked at the suspend address.
	fly, flying := flyMachine()
	address := ""
	if !flying {
		address = g.suspendURL()
	}
	g.lifecycle.mu.Lock()
	sleep := &g.lifecycle.sleep
	until, toldLever := sleep.until, sleep.lever
	sleep.lever = !flying && address == ""
	g.lifecycle.mu.Unlock()
	if !flying && address == "" {
		if !toldLever {
			log.Info().Msg("Suspend when idle is on, but no suspend address is set and this machine cannot suspend itself, so icebath stays " +
				"awake rather than quieting its chat apps for a suspend that cannot follow.")
		}
		return true
	}
	window := g.config.GetDuration(gatewayconfig.SuspendIdle)
	if time.Now().Before(until) || cmp.Or(g.active(), g.recent(window)) != "" {
		return true
	}
	dormant, direct, unwoken := g.dormant()
	g.lifecycle.mu.Lock()
	toldDirect, toldUnwoken := sleep.direct, sleep.unwoken
	sleep.direct, sleep.unwoken = len(direct) > 0, len(unwoken) > 0
	g.lifecycle.mu.Unlock()
	if len(direct) > 0 {
		if !toldDirect {
			log.Info().Strs("apps", direct).Msg("icebath is idle, but chat apps connected directly hold live connections a suspended machine " +
				"cannot wake from, so it stays awake. Reach them through a connector that holds messages, or turn them off, to allow it.")
		}
		return true
	}
	if len(unwoken) > 0 {
		if !toldUnwoken {
			log.Info().Strs("apps", unwoken).Msg("icebath is idle, but nothing would wake this machine for messages that reach these chat " +
				"apps while it sleeps, so it stays awake. Set the connector's wake address to allow it.")
		}
		return true
	}
	log.Info().Str("idle", strs.Rounded(window)).Msg("icebath is idle: quieting chat connections, then asking the host to suspend this " +
		"machine")
	var held []Dormant
	release := func() {
		for _, conn := range held {
			conn.ReleaseRedial()
		}
	}
	for _, conn := range dormant {
		if !conn.HoldRedial() {
			log.Warn().Msg("A chat connection could not hold its redial, so icebath stays awake rather than suspending unprotected")
			release()
			g.suspendAgain(suspendCooldown)
			return true
		}
		held = append(held, conn)
	}
	for _, conn := range dormant {
		if !conn.GoDormant(ctx) {
			log.Warn().Msg("A chat connection did not confirm it holds messages, so icebath stays awake rather than missing them")
			release()
			g.suspendAgain(suspendCooldown)
			return true
		}
	}
	g.suspendAgain(max(sleepLook, suspendCooldown))
	if why := cmp.Or(g.active(), g.recent(window)); why != "" {
		log.Info().Str("because", why).Msg("Something happened while the chat connections quieted, so icebath does not suspend")
		release()
		return true
	}
	g.lifecycle.mu.Lock()
	goodbye := sleep.hands.Goodbye
	g.lifecycle.mu.Unlock()
	if goodbye != nil {
		goodbye.Goodbye()
	}
	var accepted, refused bool
	if flying {
		accepted, refused = fly.suspend(ctx)
	} else {
		accepted, refused = g.requestSuspend(ctx, address)
	}
	g.lifecycle.mu.Lock()
	wait := suspendRetry
	switch {
	case accepted:
		sleep.refusals, wait = 0, 0
	case refused:
		sleep.refusals++
		base := suspendBackoff[min(sleep.refusals, len(suspendBackoff))-1]
		wait = time.Duration(float64(base) * (1 - suspendJitter + rand.Float64()*2*suspendJitter))
	}
	g.lifecycle.mu.Unlock()
	if accepted {
		if flying {
			// Fly freezes the machine seconds after it answers: the redials stay held across that gap, then are released, so after a wake
			// they reconnect at once rather than when the connector's cap runs out.
			flyFrozen(ctx)
			release()
			return true
		}
		// The held redials release themselves after the connector's cap, by when the machine has stopped; on wake they reconnect.
		return true
	}
	if goodbye != nil {
		goodbye.Awake()
	}
	release()
	g.suspendAgain(wait)
	log.Warn().Str("again", strs.Rounded(wait)).Msg("The suspend was not accepted, so the machine stays awake and icebath asks again later")
	return true
}

// suspendAgain sets the earliest time the next suspend may be asked for to wait from now, keeping a later time already set.
func (g *Gateway) suspendAgain(wait time.Duration) {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	if next := time.Now().Add(wait); next.After(g.lifecycle.sleep.until) {
		g.lifecycle.sleep.until = next
	}
}

// dormant returns the connected chat connections that can hold their messages while the machine sleeps, the names of connected chat
// apps that cannot, and the names of those that hold messages but say nothing would wake the machine for them.
func (g *Gateway) dormant() (quiet []Dormant, direct, unwoken []string) {
	g.mu.Lock()
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.mu.Unlock()
	for _, link := range links {
		conn, err := link.connection()
		if err != nil {
			continue
		}
		named := cmp.Or(link.Platform.Title, link.Platform.Name) + " (" + link.Profile() + ")"
		quieted, ok := conn.(Dormant)
		switch {
		case !ok:
			direct = append(direct, named)
		case !wakeable(conn):
			unwoken = append(unwoken, named)
		default:
			quiet = append(quiet, quieted)
		}
	}
	return quiet, direct, unwoken
}

// wakeable reports whether something wakes this machine for conn's messages while it sleeps; a connection that does not say is trusted.
func wakeable(conn any) bool {
	woken, ok := conn.(Woken)
	return !ok || woken.Wakes()
}

// requestSuspend posts the suspend address. accepted is true for a 2xx answer; refused is true for an answer that said no, as opposed to
// one that gave nothing usable (busy, a server error or no answer at all), which keeps the flat retry wait.
func (g *Gateway) requestSuspend(ctx context.Context, address string) (accepted, refused bool) {
	bounded, cancel := context.WithTimeout(ctx, suspendWait)
	defer cancel()
	request, err := http.NewRequestWithContext(bounded, http.MethodPost, address, http.NoBody)
	if err != nil {
		log.Warn().Err(err).Msg("The suspend request could not be made")
		return false, false
	}
	response, err := httpx.Client(g.config.Getenv, suspendWait).Do(request)
	if err != nil {
		log.Warn().Err(err).Msg("The suspend request failed")
		return false, false
	}
	response.Body.Close()
	return suspendAnswer(response.StatusCode, "The host")
}

// suspendAnswer reads the status a suspend request was answered with. accepted is true for a 2xx answer; refused is true for an answer
// that said no, as opposed to one that gave nothing usable (busy, a server error or no status at all), which keeps the flat retry wait.
// who names the answering side in the log.
func suspendAnswer(status int, who string) (accepted, refused bool) {
	switch {
	case status >= 200 && status < 300:
		log.Info().Int("status", status).Msg(who + " accepted the suspend of this machine")
		return true, false
	case status < 200 || status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests:
		log.Warn().Int("status", status).Msg(who + " gave no usable answer to the suspend request")
		return false, false
	}
	log.Warn().Int("status", status).Msg(who + " refused the suspend request")
	return false, true
}

// flyApp is a Fly machine this server runs on, which suspends itself through the local Machines API socket.
type flyApp struct {
	app, machine string
}

// flyMachine returns the Fly machine this server runs on, false when it does not run on one: Fly names the app and the machine in the
// environment, and the local Machines API socket must exist.
func flyMachine() (flyApp, bool) {
	fly := flyApp{app: strings.TrimSpace(os.Getenv("FLY_APP_NAME")), machine: strings.TrimSpace(os.Getenv("FLY_MACHINE_ID"))}
	if fly.app == "" || fly.machine == "" {
		return flyApp{}, false
	}
	if info, err := os.Stat(flySocket); err != nil || info.Mode()&os.ModeSocket == 0 {
		return flyApp{}, false
	}
	return fly, true
}

// suspend asks Fly, through the local Machines API socket, to suspend this machine, read like requestSuspend. Fly answers before the
// machine freezes, so an accepted suspend is followed by flyFrozen.
func (f flyApp) suspend(ctx context.Context) (accepted, refused bool) {
	bounded, cancel := context.WithTimeout(ctx, flyWait)
	defer cancel()
	address := "http://flaps/v1/apps/" + url.PathEscape(f.app) + "/machines/" + url.PathEscape(f.machine) + "/suspend"
	request, err := http.NewRequestWithContext(bounded, http.MethodPost, address, http.NoBody)
	if err != nil {
		log.Warn().Err(err).Msg("The self-suspend request could not be made")
		return false, false
	}
	local := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", flySocket)
		}}}
	response, err := local.Do(request)
	if err != nil {
		log.Warn().Err(err).Msg("The self-suspend request to the Fly Machines API failed")
		return false, false
	}
	response.Body.Close()
	return suspendAnswer(response.StatusCode, "The Fly Machines API")
}

// flyFrozen waits flyFreeze on the wall clock, in flyFreezeTick slices, or until ctx ends. The machine's monotonic clock stops while it
// is frozen, so one timer would wait out its remainder after the wake; the wall clock is past the deadline by then.
func flyFrozen(ctx context.Context) {
	deadline := time.Now().Round(0).Add(flyFreeze)
	tick := time.NewTicker(flyFreezeTick)
	defer tick.Stop()
	for time.Now().Round(0).Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// idleExit ends a server no service manager runs once it has had nothing to do for the Exit when idle time, seen idle on two looks in a
// row so one racing message cannot slip between them. Connected or configured chat apps, scheduled jobs, attached or recently active
// clients and work in progress keep it running; a sessions-only server is not held by chat apps or schedules, which it never runs.
func (g *Gateway) idleExit() {
	window := g.config.GetDuration(gatewayconfig.IdleExit)
	g.lifecycle.mu.Lock()
	end := g.lifecycle.sleep.hands.End
	g.lifecycle.mu.Unlock()
	if window <= 0 || end == nil || install.Supervised().Kind != "" {
		g.lifecycle.mu.Lock()
		g.lifecycle.sleep.idleSince, g.lifecycle.sleep.idleLooks = time.Time{}, 0
		g.lifecycle.mu.Unlock()
		return
	}
	activeNow := g.active()
	if activeNow == "" && !g.ServesSessionsOnly() {
		activeNow = g.duties()
	}
	why := activeNow
	if why == "" {
		why = g.recent(window)
	}
	now := time.Now()
	g.lifecycle.mu.Lock()
	if activeNow != "" {
		g.lifecycle.sleep.idleSince, g.lifecycle.sleep.idleLooks = time.Time{}, 0
	} else {
		if g.lifecycle.sleep.idleSince.IsZero() {
			g.lifecycle.sleep.idleSince = now
		}
		g.lifecycle.sleep.idleLooks++
	}
	since, looks := g.lifecycle.sleep.idleSince, g.lifecycle.sleep.idleLooks
	g.lifecycle.mu.Unlock()
	if why != "" || since.IsZero() || looks < 2 || time.Since(since) < window {
		return
	}
	said := fmt.Sprintf("This icebath server exited after %s with nothing to do (Exit when idle in /settings).", strs.Rounded(window))
	log.Info().Str("idle", strs.Rounded(window)).Msg("Exiting: the server started by hand had nothing to do; start it again when you need it")
	end(said)
}

// duties returns what this server runs on its own that keeps it up: chat apps turned on for a profile it serves, or scheduled jobs that
// will fire. It is empty when there are none.
func (g *Gateway) duties() string {
	if g.runner == nil {
		return ""
	}
	for _, profile := range g.runner.Scheduled() {
		cfg := g.settings(profile)
		for _, platform := range g.Platforms(cfg) {
			if g.wanted(cfg, platform) {
				return platform.Title + " is turned on for the profile " + profile
			}
		}
	}
	if scheduler, err := g.runner.Scheduler(); err == nil {
		for _, profile := range g.runner.Scheduled() {
			jobs, err := scheduler.Jobs(g.ctx, g.settings(profile))
			if err != nil {
				return "the scheduled jobs of the profile " + profile + " could not be read"
			}
			for _, job := range jobs {
				if job.On && !job.Next.IsZero() {
					return "scheduled jobs will run for the profile " + profile
				}
			}
		}
	}
	g.lifecycle.mu.Lock()
	due := g.lifecycle.sleep.due
	g.lifecycle.mu.Unlock()
	if due == nil {
		return ""
	}
	for _, profile := range g.runner.Scheduled() {
		why, err := due(g.ctx, g.settings(profile))
		if err != nil {
			// A source that cannot be read keeps the server up rather than dropping work it would have started.
			return "the background work of the profile " + profile + " could not be read"
		}
		if why != "" {
			return why
		}
	}
	return ""
}
