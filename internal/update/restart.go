package update

import (
	"cmp"
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/launch"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
)

const (
	// restartLook is how often a waiting restart looks again at the work in progress, which reports no change of its own.
	restartLook = time.Second
	// restartWarnFloor is the shortest time between two logs naming what a waiting restart still waits for.
	restartWarnFloor = 30 * time.Second
	// replyGrace is how long a restart waits before it stops this server when its answer still travels as an ordinary reply, so the
	// reply reaches whoever asked before the chat links close.
	replyGrace = 2 * time.Second
	// settleRetry and settleRetryMost bound the wait after the chat apps could not settle their input for the cutover.
	settleRetry     = 5 * time.Second
	settleRetryMost = time.Minute
)

// ServerRestart is one request to restart this server.
type ServerRestart struct {
	// By names who asked, for the log.
	By string
	// Now stops the work in progress instead of waiting for it to finish.
	Now bool
	// Planned records what the coming stop is for, such as the notice the asking chat gets once icebath is back. It runs just before
	// the stop begins, never when the restart is refused or cancelled.
	Planned func()
	// Unplanned undoes what Planned recorded when the service manager refused the restart, so icebath keeps serving as before.
	Unplanned func()
	// Ack delivers text to whoever asked before the stop begins and reports whether it arrived. Nil, or false, sends it as the reply.
	Ack func(ctx context.Context, text string) bool
	// Tell reports to whoever asked that the restart they were told about failed or was cancelled. Nil logs it only.
	Tell func(text string)
	// Update names the update receipt that records a failed restart, empty for a restart someone asked for.
	Update string
}

// Asker is the chat an update or /update restart was asked from, handed over by the chat apps (Asking). Post sends a line there now,
// Planned has it told notice once icebath is back after the restart, Unplanned undoes that for a restart that did not happen, and Tell
// reports there that the restart failed. Any field may be nil.
type Asker struct {
	Post      func(ctx context.Context, text string) error
	Planned   func(notice string)
	Unplanned func()
	Tell      func(text string)
}

// Asking hands over what finds the chat a command came from, by the profile and session it ran in.
func (u *Updater) Asking(find func(profile, session string) (Asker, bool)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restarts.asking = find
}

// Asked returns the chat a command of session in profile came from, false when it came from elsewhere or no chat apps run here.
func (u *Updater) Asked(profile, session string) (Asker, bool) {
	u.mu.Lock()
	find := u.restarts.asking
	u.mu.Unlock()
	if find == nil || session == "" {
		return Asker{}, false
	}
	return find(profile, session)
}

// askedRestart returns the restart of this server an update asks for: ask's chat is told notice once icebath is back, and hears it if
// the restart fails.
func askedRestart(update string, now bool, ask Asker, notice string) ServerRestart {
	restart := ServerRestart{By: "update", Now: now, Update: update, Unplanned: ask.Unplanned, Tell: ask.Tell}
	if ask.Planned != nil {
		restart.Planned = func() { ask.Planned(notice) }
	}
	return restart
}

// Waiting describes a restart of this server that waits for work in progress to finish.
type Waiting struct {
	Since time.Time
	By    string
	// What the restart waits for, empty while it is stopping this server.
	For string
}

// restarts holds the hand-overs a restart of this server needs and the restart that is waiting, guarded by Updater.mu.
type restarts struct {
	// busy says what work in progress holds a restart, empty when none (handed over by the kernel).
	busy func() string
	// settle has the chat apps stop taking input for the cutover and returns what resumes it when the restart does not go ahead.
	settle func(ctx context.Context) (resume func(), ok bool)
	// exit ends this process with a status for its restart policy (handed over by the kernel), nil when the kernel offers none.
	exit func(code int)
	// unmark clears the runner's planned restart mark after a refused restart (handed over by the kernel), or nil.
	unmark func()
	// asking finds the chat a command came from (handed over by the kernel), or nil.
	asking func(profile, session string) (Asker, bool)
	// pending is the restart waiting for work in progress, nil when none.
	pending *pendingRestart
}

// pendingRestart is a restart of this server that was accepted and has not stopped the server yet.
type pendingRestart struct {
	asks  []ServerRestart
	route restartRoute
	since time.Time
	// now is closed when someone asks for the restart to stop waiting.
	now    chan struct{}
	nowed  bool
	cancel context.CancelFunc
	ctx    context.Context
	// stopping is set once the cutover began, after which the restart can no longer be cancelled.
	stopping bool
}

// restartRoute is how this server is started again after it stops.
type restartRoute struct {
	sup install.Supervisor
	// exit ends the process with the restart status (launch.RestartExit) for the restart policy of its systemd unit or container.
	exit bool
	// said names the route for whoever asked.
	said string
}

// Working hands over what reports the work in progress that holds a restart of this server: replies, runs, chat input not yet taken
// and background work, empty when there is none.
func (u *Updater) Working(busy func() string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restarts.busy = busy
}

// Settling hands over the cutover barrier: the chat apps stop taking input and confirm what they fetched, so nothing fetched is lost
// when the server stops. resume undoes it when the restart does not go ahead; ok is false when an app could not settle.
func (u *Updater) Settling(settle func(ctx context.Context) (resume func(), ok bool)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restarts.settle = settle
}

// Exiting hands over what ends this process with an exit status, for a restart that the restart policy of a systemd unit or a
// container carries out.
func (u *Updater) Exiting(exit func(code int)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restarts.exit = exit
}

// Unrestarting hands over what clears the planned restart mark when a restart this server asked for was refused, so a later stop is
// announced as a shutdown again.
func (u *Updater) Unrestarting(unmark func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restarts.unmark = unmark
}

// Waiting reports the restart of this server that waits for work in progress, if any.
func (u *Updater) Waiting() (Waiting, bool) {
	u.mu.Lock()
	p, busy := u.restarts.pending, u.restarts.busy
	u.mu.Unlock()
	if p == nil {
		return Waiting{}, false
	}
	u.mu.Lock()
	w, stopping := Waiting{Since: p.since, By: cmp.Or(p.asks[0].By, "someone")}, p.stopping
	u.mu.Unlock()
	if !stopping && busy != nil {
		w.For = busy()
	}
	return w, true
}

// RestartServer restarts this server in the way the service manager or container that runs it supports, once the replies, runs and
// background work in progress finish, serving normally meanwhile. ask.Now stops that work and restarts at once, and turns a restart that
// is already waiting into one that does not wait. It refuses a server nothing would start again, because icebath never starts its own
// program. It returns a sentence for whoever asked, empty when ask.Ack already delivered it.
func (u *Updater) RestartServer(ctx context.Context, ask ServerRestart) (string, error) {
	route, refusal := u.restartRoute(ctx)
	if refusal != "" {
		return "", errors.New(refusal)
	}
	u.mu.Lock()
	busy := u.restarts.busy
	if p := u.restarts.pending; p != nil {
		stopping := p.stopping
		if !stopping {
			p.asks = append(p.asks, ask)
		}
		if ask.Now && !p.nowed && !stopping {
			p.nowed = true
			close(p.now)
		}
		u.mu.Unlock()
		switch {
		case stopping:
			return "icebath is already restarting. It will be back in a moment.", nil
		case ask.Now:
			return "Restarting icebath now via " + route.said + ". Work still in progress is stopped.", nil
		}
		return "A restart is already waiting for the work in progress to finish. Send /restart now to restart at once, or /restart " +
			"cancel to keep icebath running.", nil
	}
	p := &pendingRestart{asks: []ServerRestart{ask}, route: route, since: time.Now(), now: make(chan struct{}), nowed: ask.Now}
	if ask.Now {
		close(p.now)
	}
	p.ctx, p.cancel = context.WithCancel(u.ctx)
	u.restarts.pending = p
	u.mu.Unlock()
	working := ""
	if busy != nil && !ask.Now {
		working = busy()
	}
	text := "Restarting icebath via " + route.said + ". If it does not tell you it is back within a minute, restart it on the " +
		"computer where it runs."
	switch {
	case ask.Now:
		text = "Restarting icebath now via " + route.said + ". Work still in progress is stopped."
	case working != "":
		log.Info().Str("by", ask.By).Str("waits_for", working).Msg("A restart waits for the work in progress to finish while icebath " +
			"keeps serving")
		text = "icebath restarts via " + route.said + " once the replies, runs and background work in progress finish, and keeps " +
			"serving until then. Send /restart now to restart at once, or /restart cancel to keep it running."
	}
	acked := false
	if working == "" && ask.Ack != nil {
		acked = ask.Ack(ctx, text)
	}
	u.group.Go(func() { u.awaitRestart(p, !acked && working == "") })
	if acked {
		return "", nil
	}
	return text, nil
}

// CancelRestart cancels a restart of this server that is still waiting for work in progress, and tells the others who asked for it.
func (u *Updater) CancelRestart() (string, error) {
	u.mu.Lock()
	p := u.restarts.pending
	switch {
	case p == nil:
		u.mu.Unlock()
		return "", errors.New("No restart of this icebath server is waiting, so there is nothing to cancel.")
	case p.stopping:
		u.mu.Unlock()
		return "", errors.New("icebath is already stopping for the restart, so it can no longer be cancelled.")
	}
	u.restarts.pending = nil
	u.mu.Unlock()
	p.cancel()
	for _, ask := range p.asks {
		// An update's receipt records that the new version waits for the next restart.
		if ask.Update != "" {
			u.note(ask.Update, "The restart onto the new version was cancelled, so icebath runs the earlier version until it restarts.")
		}
		if ask.Tell != nil {
			ask.Tell("The restart of icebath you asked for was cancelled. icebath keeps running.")
		}
	}
	log.Info().Msg("A waiting restart was cancelled; icebath keeps serving")
	return "The waiting restart is cancelled. icebath keeps running.", nil
}

// awaitRestart waits until no work is in progress, or until someone asks for the restart to stop waiting, then has the chat apps settle
// their input and restarts this server. graced waits a moment first so an answer sent as an ordinary reply reaches whoever asked.
func (u *Updater) awaitRestart(p *pendingRestart, graced bool) {
	warn := u.config.GetDuration(updatesconfig.RestartWarning)
	began := time.Now()
	next := began.Add(warn)
	look := time.NewTicker(restartLook)
	defer look.Stop()
	failures := 0
	var resume func()
	for {
		forced := false
		select {
		case <-p.now:
			forced = true
		default:
		}
		if forced {
			log.Warn().Str("waits_for", u.working()).Msg("Restart asked to stop waiting: stopping icebath now and the work in progress with it")
			break
		}
		if u.working() == "" {
			released, ok, err := u.cutover(p)
			if err == nil && ok {
				resume = released
				break
			}
			if err != nil {
				// A failed barrier keeps the restart waiting and icebath serving, retried on a growing delay.
				failures++
				delay := min(settleRetryMost, settleRetry<<min(failures-1, 4))
				log.Warn().Err(err).Str("retry", delay.String()).Msg("The chat apps could not settle their input for the restart; icebath keeps " +
					"serving and tries again")
				if !u.restartPause(p, delay) {
					return
				}
				continue
			}
		}
		if now := time.Now(); !now.Before(next) {
			log.Warn().Str("waited", now.Sub(began).Round(time.Second).String()).Str("waits_for", u.working()).
				Msg("A restart still waits; work in progress is not stopped unless someone sends /restart now")
			next = now.Add(max(warn, restartWarnFloor))
		}
		select {
		case <-look.C:
		case <-p.now:
		case <-p.ctx.Done():
			return
		}
	}
	u.mu.Lock()
	if u.restarts.pending != p {
		u.mu.Unlock()
		return
	}
	p.stopping = true
	asks := append([]ServerRestart(nil), p.asks...)
	mark := u.restarting
	u.mu.Unlock()
	log.Info().Str("waited", time.Since(began).Round(100*time.Millisecond).String()).Msg("Restarting icebath now that no work holds it")
	if graced && !u.restartPause(p, replyGrace) {
		return
	}
	if mark != nil {
		mark()
	}
	for _, ask := range asks {
		if ask.Planned != nil {
			ask.Planned()
		}
	}
	err := u.restartVia(p.route)
	if err == nil {
		return
	}
	log.Error().Err(err).Msg("The service manager refused to restart icebath; it keeps serving")
	u.mu.Lock()
	unmark := u.restarts.unmark
	if u.restarts.pending == p {
		u.restarts.pending = nil
	}
	u.mu.Unlock()
	if resume != nil {
		resume()
	}
	if unmark != nil {
		unmark()
	}
	said := "icebath could not restart: " + strings.TrimSuffix(err.Error(), ".") + ". It keeps running. Restart it on the computer " +
		"where it runs."
	if p.route.sup.Kind != "" {
		said = strings.TrimSuffix(said, ".") + " with: " + restartCommand(p.route.sup)
	}
	for _, ask := range asks {
		if ask.Unplanned != nil {
			ask.Unplanned()
		}
		if ask.Update != "" {
			u.note(ask.Update, "Failed to restart server automatically: "+err.Error())
		}
		if ask.Tell != nil {
			ask.Tell(said)
		}
	}
}

// restartPause waits d unless the restart is cancelled, reporting whether it was not.
func (u *Updater) restartPause(p *pendingRestart, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-p.ctx.Done():
		return false
	}
}

// working returns what work in progress holds a restart, empty when none or when nothing reports it.
func (u *Updater) working() string {
	u.mu.Lock()
	busy := u.restarts.busy
	u.mu.Unlock()
	if busy == nil {
		return ""
	}
	return busy()
}

// cutover has the chat apps settle their input and confirms on a fresh look that no work started meanwhile. ok is false when work
// came in, and the input is then resumed. resume undoes the settle if the restart is refused later.
func (u *Updater) cutover(p *pendingRestart) (resume func(), ok bool, err error) {
	u.mu.Lock()
	settle := u.restarts.settle
	u.mu.Unlock()
	if settle == nil {
		return nil, u.working() == "", nil
	}
	resume, settled := settle(p.ctx)
	if !settled {
		if resume != nil {
			resume()
		}
		return nil, false, errors.New("a chat app did not confirm the input it fetched")
	}
	select {
	case <-p.now:
	default:
		if p.ctx.Err() != nil || u.working() != "" {
			if resume != nil {
				resume()
			}
			return nil, false, nil
		}
	}
	return resume, true, nil
}

// restartVia starts the restart: the process ends for its restart policy, or the service manager is asked to restart it.
func (u *Updater) restartVia(route restartRoute) error {
	if route.exit {
		u.mu.Lock()
		exit := u.restarts.exit
		u.mu.Unlock()
		if exit == nil {
			return errors.New("this process cannot end with a restart status")
		}
		exit(launch.RestartExit)
		return nil
	}
	return u.restartOwn(route.sup)
}

// restartRoute works out how this server is started again after it stops, or returns why nothing would start it.
func (u *Updater) restartRoute(ctx context.Context) (restartRoute, string) {
	sup := install.Supervised()
	u.mu.Lock()
	exits, task := u.restarts.exit != nil, u.task != nil
	u.mu.Unlock()
	switch {
	case sup.Kind == install.Task && !task:
		return restartRoute{}, "This icebath server runs under a scheduled task, but no task restart is available in this process. " +
			"Restart it on the computer where it runs."
	case sup.Kind == install.Systemd && sup.Scope != "user" && os.Geteuid() != 0 && exits && restartsOnFailure(ctx, sup):
		// A system unit is restarted by its own policy, which needs no administrator rights.
		return restartRoute{sup: sup, exit: true, said: sup.Said()}, ""
	case sup.Kind != "":
		return restartRoute{sup: sup, said: sup.Said()}, ""
	case containerized() && exits:
		return restartRoute{exit: true, said: "the restart policy of its container"}, ""
	case containerized():
		return restartRoute{}, "This icebath server runs in a container and cannot end itself for the container's restart policy here. " +
			"Restart the container."
	}
	return restartRoute{}, "This icebath server was started by hand, so nothing would start it again after it stops. Restart it on " +
		"the computer where it was started, or install it as a service to restart it from here."
}

// restartsOnFailure reports whether the systemd unit sup starts the server again after it exits with the restart status: its restart
// policy restarts after a failure status, or the unit forces a restart on that status.
func restartsOnFailure(ctx context.Context, sup install.Supervisor) bool {
	argv := []string{"systemctl"}
	if sup.Scope == "user" {
		argv = append(argv, "--user")
	}
	out, err := systemOutput(ctx, append(argv, "show", "--property=Restart", "--property=RestartForceExitStatus", sup.Name)...)
	if err != nil {
		return false
	}
	for line := range strings.Lines(out) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch name {
		case "Restart":
			if value == "on-failure" || value == "always" {
				return true
			}
		case "RestartForceExitStatus":
			if slices.Contains(strings.Fields(value), strconv.Itoa(launch.RestartExit)) {
				return true
			}
		}
	}
	return false
}

// containerized reports whether this process runs inside a Docker or Podman container, whose restart policy starts it again.
func containerized() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}
