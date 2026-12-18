package kernel

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

const (
	// hostTries bounds how often a window that finds its settings folder held by another process attaches to that process and then
	// tries to host the folder again, before it serves its own sessions without sharing them.
	hostTries = 3
	// refollow is the pause before a window watches its host again after the watch broke while the folder's control channel still
	// names that same host.
	refollow = time.Second
	// holderWait bounds one wait for the exit of a process that holds the settings folder while it closes or does not answer, after which
	// the window looks at the folder again.
	holderWait = time.Hour
)

// sharing is a window's place among the terminals of its settings folder: the publication of its in-process server while it hosts the
// folder, the host on this computer it attached to otherwise, and what the next join tells the person after that host stopped.
type sharing struct {
	mu sync.Mutex
	// hosted is the window's publication, nil while it hosts nothing.
	hosted *server.Hosted
	// joined is the host on this computer the window attached to last, a zero identity when it attached to none.
	joined server.Identity
	// release closes the latest local-host connection (nil if none is open).
	release func()
	// told is the instance of the window host the person was last told this window shares the sessions of.
	told string
	// left is set from the moment the host this window followed stopped hosting until the next join settled what happens instead.
	left *leaving
	// claiming ends the claim under way, nil while the window claims nothing.
	claiming context.CancelFunc
	// unhosted prevents background claims from publishing after shutdown or leaveHost begins.
	unhosted bool
	// closing tracks the hand-over watchers, the claims and the publications closing in the background.
	closing sync.WaitGroup
}

// leaving is what a window learned about the host it followed when that host stopped hosting the folder.
type leaving struct {
	// window is set when that host was a terminal window, and replaced when a server took the folder over from it.
	window, replaced bool
}

// hosts reports whether this process publishes its in-process server as the host of its settings folder. A window that handed the
// folder over to a server still serves the terminals attached to it, but publishes nothing.
func (p *Program) hosts() bool {
	p.share.mu.Lock()
	defer p.share.mu.Unlock()
	return p.share.hosted != nil && p.share.hosted.Publishing()
}

// following reports whether a hand-over is under way: the host this window followed stopped hosting the folder, and the next join has
// not settled yet. Such a join never asks the service manager to start a stopped service, so a server stopped on purpose stays
// stopped and the windows share the folder instead.
func (p *Program) following() bool {
	p.share.mu.Lock()
	defer p.share.mu.Unlock()
	return p.share.left != nil
}

// joinedHost records the local host a join attached to, or a zero identity if not attached.
func (p *Program) joinedHost(identity server.Identity) {
	p.share.mu.Lock()
	p.share.joined = identity
	p.share.mu.Unlock()
}

// keepJoin stores release to close the local-host connection on unjoin, closing any earlier join connection first so the window
// never keeps two open.
func (p *Program) keepJoin(release func()) {
	p.share.mu.Lock()
	before := p.share.release
	p.share.release = release
	p.share.mu.Unlock()
	if before != nil {
		before()
	}
}

// unjoin closes the latest local-host connection if still open. Joins call it before reconnecting
// after a frontend returns, and Start defers it on exit so keepalive connections are not leaked.
func (p *Program) unjoin() {
	p.keepJoin(nil)
}

// fallen reports whether the window runs on its own server for now in place of the server it should use: one that did not answer, or one
// it cannot move to while its sessions are busy here.
func (p *Program) fallen() bool {
	p.reachMu.Lock()
	defer p.reachMu.Unlock()
	return p.reach.Fell != ""
}

// errUnhosted reports that the window stopped hosting its settings folder or switched to another server.
var errUnhosted = errors.New("this window no longer hosts its settings folder")

// host settles the window's place among the terminals of its settings folder at the start of each run. A window that serves its
// sessions in process publishes that server, so the next terminal attaches to it instead of serving the folder a second time. When
// another process published first, a server or a window that opened at the same moment, the window attaches to it instead, unless its
// own sessions are busy here. When that process is closing, the window serves its own sessions now and shares them once it is gone. A
// window that uses another server stops publishing, and the terminals attached to it move to the next host. It returns the connection
// the window runs on.
func (p *Program) host(ctx context.Context, conn *connect.Client) (*connect.Client, error) {
	p.unclaim()
	for tries := 1; ; tries++ {
		if p.st.Running() != "" {
			// The window uses another server: the terminals attached here move to the next host.
			p.unshare()
			p.settled(false)
			return conn, nil
		}
		hosting, err := p.publish(ctx, ctx)
		switch {
		case hosting:
			p.settled(true)
			return conn, nil
		case ctx.Err() != nil:
			return conn, nil
		case errors.Is(err, errUnhosted) && p.st.Running() != "":
			continue
		case errors.Is(err, errUnhosted):
			p.settled(false)
			return conn, nil
		case !errors.Is(err, server.ErrControlConflict):
			log.Warn().Err(err).Msg("Failed to share sessions with other local terminals")
			p.say("Could not share sessions with other local terminals: " + err.Error() + " Other terminals will show sessions " +
				"running here as read-only.")
			p.settled(false)
			return conn, nil
		}
		// Another process holds the folder: attach to it when it takes terminals now or soon, unless the sessions here are busy.
		seen := client.Observe(ctx, p.Config.Dir())
		action, _ := client.Next(seen)
		switch {
		case ctx.Err() != nil:
			return conn, nil
		case p.fallen():
			p.settled(false)
			return conn, nil
		case seen.State == client.StateDraining, seen.Reason == client.ReasonControlTimeout:
			// The holder is closing or does not answer: serve here now, and host the folder once the holder is gone.
			p.claim(ctx, seen.Identity.PID)
			p.settled(false)
			return conn, nil
		case tries >= hostTries, action != client.ActAttach && action != client.ActWaitOwner && action != client.ActWaitService &&
			action != client.ActWaitUpdate:
			why := "it does not take this terminal."
			if seen.Why != nil {
				why = seen.Why.Error()
			}
			log.Warn().Str("state", seen.State).Str("reason", seen.Reason).Msg("This window serves its own sessions without sharing them")
			p.say("Another icebath process holds this settings folder, and this window cannot attach to it, so it serves its own " +
				"sessions without sharing them: " + why)
			p.settled(false)
			return conn, nil
		}
		joined, _, err := p.joinFn(ctx, p.window.Profile(), true)
		if err != nil {
			return nil, err
		}
		conn = joined
	}
}

// publish makes this window the host of its settings folder unless it already is. It reports whether the window hosts the folder, and
// fails with server.ErrControlConflict while another process holds it. A publication yielded to a server keeps serving the terminals
// already attached to it until the window publishes again, which moves them to the new publication. runCtx is the window's run context
// for the hand-over watcher, and gateCtx bounds this claim attempt so canceling it refuses the publish.
func (p *Program) publish(runCtx, gateCtx context.Context) (bool, error) {
	p.share.mu.Lock()
	defer p.share.mu.Unlock()
	if gateCtx.Err() != nil {
		return false, gateCtx.Err()
	}
	if p.share.unhosted || p.st.Running() != "" {
		return false, errUnhosted
	}
	earlier := p.share.hosted
	if earlier != nil && earlier.Publishing() {
		return true, nil
	}
	// An earlier publication that is not publishing holds the control channel no more: a server it handed the folder over to took it,
	// which keeps this one from opening it while that server lives.
	// Keep spawned child processes in this process tree after intermediate parents exit so the
	// control channel still distinguishes agent-spawned processes from user processes.
	p.Server.Adopt()
	hosted, err := p.Server.Host(runCtx)
	if err != nil {
		return false, err
	}
	if earlier != nil {
		// The terminals still attached to the earlier publication move to this one.
		earlier.Drop()
		p.share.closing.Go(earlier.Close)
	}
	p.share.hosted = hosted
	// A delayed claim can succeed after the initial scheduling decision.
	p.rn.Schedules(p.st.Unreached() == "" && hosted.Publishing())
	p.share.closing.Go(func() { p.handOver(runCtx, hosted) })
	return true, nil
}

// claim waits in the background, while the window serves its own sessions, for holder, the process that holds the settings folder while
// it closes or does not answer, to exit, then makes the window the folder's host. When a host that takes terminals answered first, such
// as a server that restarted or a window that took the folder over, the window moves to it instead. A holder of zero is any other
// window or server of the folder. It waits on the operating system's exit notification of that process, and ends when the window's run
// ends or the window settles its place again.
func (p *Program) claim(ctx context.Context, holder int) {
	watch, cancel := context.WithCancel(ctx)
	p.share.mu.Lock()
	if p.share.unhosted {
		p.share.mu.Unlock()
		cancel()
		return
	}
	prev := p.share.claiming
	p.share.claiming = cancel
	p.share.mu.Unlock()
	if prev != nil {
		prev()
	}
	p.share.closing.Go(func() {
		defer cancel()
		for {
			waited := p.awaitHolder(watch, holder)
			if watch.Err() != nil || p.st.Running() != "" || p.hosts() {
				return
			}
			seen := client.Observe(watch, p.Config.Dir())
			switch {
			case watch.Err() != nil:
				return
			case seen.State == client.StateAbsent:
				hosting, err := p.publish(ctx, watch)
				switch {
				case hosting:
					log.Info().Msg("The process that held this settings folder is gone, so this window hosts it")
					p.say("The process that held this settings folder is gone, so this window shares its sessions with the other " +
						"terminals of this computer now.")
				case errors.Is(err, errUnhosted), errors.Is(err, context.Canceled),
					errors.Is(err, context.DeadlineExceeded), watch.Err() != nil:
				case !errors.Is(err, server.ErrControlConflict):
					log.Warn().Err(err).Msg("Failed to share sessions with other local terminals")
				case !p.fallen():
					// Another terminal took the folder at the same moment: the window moves to it.
					p.move(p.window.Profile())
				}
				return
			case seen.State == client.StateReady, seen.State == client.StateHosted,
				seen.State == client.StateStarting && seen.Reason != client.ReasonControlTimeout:
				// A host that takes terminals came up, or is coming up: the window moves to it.
				if !p.fallen() {
					p.move(p.window.Profile())
				}
				return
			case waited && (seen.State == client.StateDraining || seen.Reason == client.ReasonControlTimeout):
				// Another holder closes or does not answer now: wait for that one in turn.
				holder = seen.Identity.PID
			default:
				// Something keeps the folder from this window for good, such as a holder it cannot reach, or one that is neither gone nor
				// registered as a process it could wait for.
				log.Info().Str("state", seen.State).Str("reason", seen.Reason).
					Msg("This window serves its own sessions without sharing them, as the folder's holder stays")
				return
			}
		}
	})
}

// awaitHolder waits until holder exits, or any other window or server process of the settings folder when holder is zero, on the
// operating system's exit notification, or until ctx ends. It reports whether it waited for one: false means no such process is
// registered, so there is nothing to wait for.
func (p *Program) awaitHolder(ctx context.Context, holder int) bool {
	var holders []install.Process
	for _, process := range install.OfSettings(install.Processes(), p.Config.Dir()) {
		if process.PID == os.Getpid() || process.Purpose != install.Window && process.Purpose != install.Server {
			continue
		}
		if holder <= 0 || process.PID == holder {
			holders = append(holders, process)
		}
	}
	if len(holders) == 0 {
		return false
	}
	waiting, stop := context.WithCancel(ctx)
	defer stop()
	// exited gets one value per holder whose wait ended, true when it exited; the buffer lets each watcher end without a reader.
	exited := make(chan bool, len(holders))
	for _, process := range holders {
		go func() { exited <- process.Exited(waiting, holderWait) }()
	}
	for range holders {
		select {
		case <-ctx.Done():
			return true
		case gone := <-exited:
			if gone {
				return true
			}
		}
	}
	// Every wait reached holderWait: the holders are looked at again.
	return true
}

// unclaim ends a claim an earlier run started.
func (p *Program) unclaim() {
	p.share.mu.Lock()
	cancel := p.share.claiming
	p.share.claiming = nil
	p.share.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// settled tells the person what a hand-over led to once the window's join settled, or which window it shares the sessions of when it
// attached to one, and ends the hand-over. hosting is set when the window hosts the folder now.
func (p *Program) settled(hosting bool) {
	p.share.mu.Lock()
	left, joined, told := p.share.left, p.share.joined, p.share.told
	p.share.left = nil
	attached := p.attached.Load() && p.st.Running() != "" && joined.Instance != ""
	if attached && joined.Window {
		p.share.told = joined.Instance
	}
	p.share.mu.Unlock()
	var cause string
	switch {
	case left != nil && left.replaced:
		cause = "An icebath server took this settings folder over from the window that hosted it"
	case left != nil && left.window:
		cause = "The icebath window that hosted this settings folder stopped hosting it"
	case left != nil:
		cause = "The icebath server of this settings folder stopped"
	case attached && joined.Window && joined.Instance != told:
		p.say("This window shares the sessions of the icebath window process " + strconv.Itoa(joined.PID) + ", which hosts this " +
			"settings folder. Closing that window hands them over to the next terminal.")
		return
	default:
		return
	}
	switch {
	case hosting:
		p.say(cause + ", so this window hosts its sessions now.")
	case attached && joined.Window:
		p.say(cause + ", so this window attached to the icebath window process " + strconv.Itoa(joined.PID) + " that hosts it now.")
	case attached:
		p.say(cause + ", so this window attached to the icebath server that serves it now.")
	case p.st.Running() == "":
		p.say(cause + ", so this window serves its own sessions now.")
	default:
		p.say(cause + ".")
	}
}

// sayJoined shows what a rejoin said, unless a hand-over is under way: then settled says what the hand-over led to instead, and only
// a join held back by busy sessions here explains itself.
func (p *Program) sayJoined(said string) {
	if p.following() && !p.fallen() {
		return
	}
	p.say(said)
}

// handOver tells the person when a server starting for the settings folder took the folder over from this window. New terminals attach
// to that server from then on, while this window keeps serving its own sessions and the terminals already attached to it until it
// closes or moves to another server, so no session it created turns read-only for them meanwhile. It ends when the publication closes
// or ctx ends.
func (p *Program) handOver(ctx context.Context, hosted *server.Hosted) {
	select {
	case <-ctx.Done():
		return
	case <-hosted.Closed():
		return
	case <-hosted.Yielded():
	}
	p.share.mu.Lock()
	if p.share.unhosted || p.share.hosted != hosted || p.st.Running() != "" {
		p.share.mu.Unlock()
		return
	}
	p.rn.Schedules(p.st.Unreached() == "" && hosted.SuccessorOffers(gateway.SessionsOnlyFeature))
	p.share.mu.Unlock()
	// Reclaim hosting and scheduled work once that specific successor server exits.
	p.share.closing.Go(func() { p.outlive(ctx, hosted) })
	log.Info().Int("attached", hosted.Attached()).
		Msg("Yielded settings folder hosting to newly started icebath server")
	p.say("An icebath server started for this settings folder, and new terminals will attach to it. This window will keep serving " +
		"its own sessions and existing attached terminals until it closes.")
}

// outlive waits via OS process-exit notification (without polling) for the server that took over
// hosting from hosted to exit, then re-publishes this window as host and restores its scheduled
// work. It ignores unregistered successor processes (such as ones that failed during startup).
// If another server or window already owns the folder when the successor exits, outlive waits
// for that holder instead. Exits when ctx ends, the window re-publishes or stops sharing, or
// hosted closes.
func (p *Program) outlive(ctx context.Context, hosted *server.Hosted) {
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-hosted.Closed():
			cancel()
		case <-watch.Done():
		}
	}()
	holder := hosted.Successor()
	for {
		waited := p.awaitHolder(watch, holder)
		p.share.mu.Lock()
		still := p.share.hosted == hosted && !p.share.unhosted && p.st.Running() == ""
		p.share.mu.Unlock()
		if watch.Err() != nil || !still {
			return
		}
		seen := client.Observe(watch, p.Config.Dir())
		switch {
		case watch.Err() != nil:
			return
		case seen.State == client.StateAbsent:
			hosting, err := p.publish(ctx, watch)
			switch {
			case hosting:
				log.Info().Int("server", hosted.Successor()).Msg("Successor server exited, resuming window hosting for this settings folder")
				p.say("The icebath server that took over this settings folder stopped, so this window is hosting its sessions again.")
			case errors.Is(err, errUnhosted), errors.Is(err, context.Canceled),
				errors.Is(err, context.DeadlineExceeded), watch.Err() != nil:
			case errors.Is(err, server.ErrControlConflict):
				// Another terminal or server claimed the folder concurrently, so wait on that holder next.
				if next := p.holderNow(watch); next > 0 {
					holder = next
					continue
				}
			default:
				log.Warn().Err(err).Msg("Failed to resume hosting settings folder after successor server stopped")
			}
			return
		case seen.Identity.PID == os.Getpid():
			return
		case seen.Identity.PID > 0 && (seen.Identity.PID != holder || waited) && p.registered(seen.Identity.PID):
			// Wait on the active holder if a wait timed out or another registered host took over.
			holder = seen.Identity.PID
		case seen.Identity.PID == 0 && waited:
			// Wait for any registered window or server process when the current holder cannot be identified.
			holder = 0
		default:
			// Stop watching if the current holder is not a tracked process for this settings folder.
			log.Info().Int("holder", seen.Identity.PID).Str("state", seen.State).Str("reason", seen.Reason).
				Msg("Keeping local sessions only because the current settings folder holder cannot be watched")
			return
		}
	}
}

// holderNow returns the PID currently owning the control channel, or 0 if unreachable or self.
func (p *Program) holderNow(ctx context.Context) int {
	seen := client.Observe(ctx, p.Config.Dir())
	if seen.Identity.PID == os.Getpid() {
		return 0
	}
	return seen.Identity.PID
}

// registered reports whether pid is another live window or server process for this settings folder.
func (p *Program) registered(pid int) bool {
	return slices.ContainsFunc(install.OfSettings(install.Processes(), p.Config.Dir()), func(process install.Process) bool {
		return process.PID == pid && process.PID != os.Getpid() && (process.Purpose == install.Window || process.Purpose == install.Server)
	})
}

// localSchedules serializes the initial decision with a concurrent yield or delayed claim.
func (p *Program) localSchedules(ctx context.Context) {
	p.share.mu.Lock()
	if p.share.unhosted || p.st.Running() != "" || p.st.Unreached() != "" {
		p.share.mu.Unlock()
		return
	}
	if hosted := p.share.hosted; hosted != nil {
		p.rn.Schedules(hosted.Publishing() || hosted.SuccessorOffers(gateway.SessionsOnlyFeature))
		p.share.mu.Unlock()
		return
	}
	p.share.mu.Unlock()

	alone := !p.otherLocalHost(ctx)
	p.share.mu.Lock()
	defer p.share.mu.Unlock()
	if p.share.unhosted || p.st.Running() != "" || p.st.Unreached() != "" {
		return
	}
	if hosted := p.share.hosted; hosted != nil {
		alone = hosted.Publishing() || hosted.SuccessorOffers(gateway.SessionsOnlyFeature)
	}
	p.rn.Schedules(alone)
}

// otherLocalHost reports whether another live icebath server or window hosts this settings folder right now.
func (p *Program) otherLocalHost(ctx context.Context) bool {
	seen := client.Observe(ctx, p.Config.Dir())
	if seen.Identity.PID == os.Getpid() {
		return false
	}
	switch seen.State {
	case client.StateReady, client.StateHosted, client.StateStarting:
		return true
	}
	return false
}

// unshare stops publishing the window's in-process server once the window uses another server. The terminals attached here move to the
// next host, and the publication closes in the background once they left.
func (p *Program) unshare() {
	p.share.mu.Lock()
	hosted := p.share.hosted
	p.share.hosted = nil
	p.share.mu.Unlock()
	if hosted == nil {
		return
	}
	// The control channel closes before the terminals hear it, so they find the folder free and do not wait for this window, which
	// goes on as a client of the other server.
	hosted.Drop()
	p.share.closing.Go(hosted.Close)
}

// leaveHost tells the terminals attached to this window that it is closing, once its last run ended. They wait until this process has
// finished closing, then one of them hosts the folder and the others attach to it.
func (p *Program) leaveHost() {
	p.share.mu.Lock()
	p.share.unhosted = true
	hosted := p.share.hosted
	p.share.mu.Unlock()
	p.unclaim()
	if hosted != nil {
		hosted.Leave()
	}
}

// unhost drains attached terminals and stops the shared-session HTTP listener while stores, config and logs are open, returning a
// function that closes the control channel once sessions and the process record have closed.
func (p *Program) unhost() func() {
	p.share.mu.Lock()
	p.share.unhosted = true
	hosted := p.share.hosted
	p.share.hosted = nil
	p.share.mu.Unlock()
	p.unclaim()
	if hosted != nil {
		hosted.Drain()
	}
	p.share.closing.Wait()
	if hosted == nil {
		return func() {}
	}
	return hosted.Close
}

// follow watches the host on this computer the window attached to, until the returned function runs once the window's run ended. When
// that host stops hosting the settings folder, the window rejoins and attaches to the next host or hosts the folder itself, instead of
// talking to a process that is gone.
func (p *Program) follow(ctx context.Context, conn *connect.Client) func() {
	if !p.attached.Load() {
		return func() {}
	}
	watch, cancel := context.WithCancel(ctx)
	var done sync.WaitGroup
	done.Go(func() { p.watchHost(watch, conn) })
	return func() {
		cancel()
		done.Wait()
	}
}

// watchHost follows the host behind conn until it stops hosting the folder or ctx ends. A watch that breaks while the folder's control
// channel still names the same host is opened again, so only a host that is gone or replaced moves the window; a host that refuses the
// watch hostTries times in a row before saying anything is left unwatched. Once the window moves, the watch stays open until ctx ends,
// so a host that is closing waits for this window to leave.
func (p *Program) watchHost(ctx context.Context, conn *connect.Client) {
	hosts := serverv1connect.NewServerServiceClient(conn)
	refused := 0
	for {
		stream, err := hosts.Hosting(ctx, &serverv1.HostingRequest{})
		opened := err == nil
		shut := func() {
			if opened {
				stream.Close()
			}
		}
		var seen *serverv1.HostingEvent
		for err == nil {
			var event *serverv1.HostingEvent
			if event, err = stream.Receive(); err == nil {
				seen, refused = event, 0
				if event.GetLeaving() {
					break
				}
			}
		}
		if seen == nil {
			refused++
		}
		switch {
		case ctx.Err() != nil:
			shut()
			return
		case err == nil:
			// The host said it is leaving.
		case connect.CodeOf(err) == connect.CodeUnimplemented, refused >= hostTries && p.sameHost(ctx):
			// A host that does not report its hosting leaves nothing to follow.
			log.Debug().Err(err).Msg("The host of this settings folder does not report its hosting, so this window does not follow it")
			shut()
			return
		case p.sameHost(ctx):
			shut()
			pause := time.NewTimer(refollow)
			select {
			case <-ctx.Done():
				pause.Stop()
				return
			case <-pause.C:
			}
			continue
		}
		p.share.mu.Lock()
		gone := &leaving{window: p.share.joined.Window}
		if seen != nil {
			gone.window, gone.replaced = seen.GetWindow(), seen.GetReplaced()
		}
		p.share.left = gone
		p.share.mu.Unlock()
		log.Info().Bool("window", gone.window).Bool("replaced", gone.replaced).AnErr("watch", err).
			Msg("The host of this settings folder stopped hosting it, so this window rejoins")
		p.move(p.window.Profile())
		<-ctx.Done()
		shut()
		return
	}
}

// sameHost reports whether the folder's control channel still names the host the window attached to, ready for terminals.
func (p *Program) sameHost(ctx context.Context) bool {
	p.share.mu.Lock()
	joined := p.share.joined
	p.share.mu.Unlock()
	if joined.Instance == "" {
		return false
	}
	wait := max(p.Config.GetDuration(appconfig.RequestWait), localFloor)
	for range 2 {
		if ctx.Err() != nil {
			return false
		}
		asked, cancel := context.WithTimeout(ctx, wait)
		var now server.Identity
		err := server.Query(asked, p.Config.Dir(), server.VerbIdentify, nil, &now)
		cancel()
		if err == nil {
			return now.Instance == joined.Instance && now.State == server.StateReady
		}
		if !hostProcessAlive(p.Config.Dir(), joined.PID) {
			return false
		}
	}
	return hostProcessAlive(p.Config.Dir(), joined.PID) && client.Observe(ctx, p.Config.Dir()).Reason == client.ReasonControlTimeout
}

func hostProcessAlive(dir string, pid int) bool {
	if pid <= 0 {
		return false
	}
	for _, proc := range install.OfSettings(install.Processes(), dir) {
		if proc.PID == pid {
			return true
		}
	}
	return false
}
