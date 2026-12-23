package kernel

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

const (
	// hostTries bounds how often an embedded server that found its settings folder held publishes again because the holder let the
	// folder go meanwhile, before it serves its own sessions without sharing them.
	hostTries = 3
	// holderWait bounds one wait for the exit of a process that holds the settings folder, after which the server looks at the folder
	// again.
	holderWait = time.Hour
)

// errUnhosted reports that the embedded server stopped sharing its sessions, which it does from the moment it starts to stop.
var errUnhosted = errors.New("This icebath server no longer shares its sessions with the other clients of this computer.")

// sharing is an embedded server's place among the processes of its settings folder: its publication while it hosts the folder, the
// claim it waits on while another process holds the folder, and the goroutines that follow both.
type sharing struct {
	mu sync.Mutex
	// hosted is the server's publication, nil while it publishes nothing. A publication a standalone server took over stays here while
	// it serves the clients attached to it.
	hosted *server.Hosted
	// claiming ends the claim under way, nil while the server claims nothing.
	claiming context.CancelFunc
	// unhosted is set once the server starts to stop, after which nothing publishes the folder again.
	unhosted bool
	// closing tracks the hand-over watchers, the claims and the publications closing in the background.
	closing sync.WaitGroup
}

// hosts reports whether this server publishes its settings folder now. A server that handed the folder over to a standalone server
// still serves the clients attached to it, but publishes nothing.
func (e *Embedded) hosts() bool {
	e.share.mu.Lock()
	defer e.share.mu.Unlock()
	return e.share.hosted != nil && e.share.hosted.Publishing()
}

// settle finds this server's place among the processes of its settings folder at the start. It publishes the folder, so the other
// clients of this computer attach to this server instead of serving the folder a second time. When another process published first and
// takes clients now or soon, settle returns *Held and the program attaches to that process instead. When that process closes or does
// not answer, the server serves its own sessions now and publishes the folder once the process is gone. When the folder stays held for
// good, the server serves its own sessions without sharing them and says why.
func (e *Embedded) settle(ctx context.Context) error {
	for tries := 1; ; tries++ {
		hosting, err := e.publish(ctx, ctx)
		switch {
		case hosting:
			address := e.Address()
			e.published(EventPublished, address, "This program shares the sessions of this settings folder with the other clients of "+
				"this computer at "+address+".")
			return nil
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case !errors.Is(err, server.ErrControlConflict) && e.listen != "":
			// The program named the address to serve at, so a server that cannot listen there does not start in its place.
			return err
		case !errors.Is(err, server.ErrControlConflict):
			log.Warn().Err(err).Msg("Failed to share sessions with the other clients of this computer")
			e.unshared(0, "This program could not share its icebath sessions with the other clients of this computer: "+said(err.Error())+
				" They see the sessions running here as read-only.")
			e.localSchedules(ctx)
			return nil
		}
		// Another process holds the folder: attach to it when it takes clients now or soon.
		seen := client.Observe(ctx, e.dir)
		action, _ := client.Next(seen)
		switch {
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case seen.State == client.StateDraining, seen.Reason == client.ReasonControlTimeout:
			// The holder is closing or does not answer: serve here now, and publish the folder once the holder is gone.
			e.unshared(seen.Identity.PID, "Another icebath process holds this settings folder while it closes, or does not answer, so "+
				"this program serves its own sessions without sharing them until that process is gone.")
			e.claim(ctx, seen.Identity.PID)
			e.localSchedules(ctx)
			return nil
		case seen.State == client.StateAbsent && tries < hostTries:
			// The holder let the folder go since this server tried to publish it.
			continue
		case action == client.ActAttach, action == client.ActWaitOwner, action == client.ActWaitService, action == client.ActWaitUpdate:
			return &Held{Observation: seen}
		}
		why := "it takes no clients."
		if seen.Why != nil {
			why = said(seen.Why.Error())
		}
		log.Warn().Str("state", seen.State).Str("reason", seen.Reason).
			Msg("The embedded icebath server serves its own sessions without sharing them, as the folder's holder takes no clients")
		e.unshared(seen.Identity.PID, "Another icebath process holds this settings folder, and this program cannot attach to it, so it "+
			"serves its own sessions without sharing them: "+why)
		e.localSchedules(ctx)
		return nil
	}
}

// publish makes this server the host of its settings folder unless it is already. It reports whether the server hosts the folder, and
// fails with server.ErrControlConflict while another process holds it. A publication a standalone server took over keeps serving the
// clients already attached to it until this server publishes again, which moves them to the new publication. runCtx is the server's
// context for the hand-over watcher, and gateCtx bounds this attempt, so ending it refuses the publish.
func (e *Embedded) publish(runCtx, gateCtx context.Context) (bool, error) {
	e.share.mu.Lock()
	defer e.share.mu.Unlock()
	if gateCtx.Err() != nil {
		return false, gateCtx.Err()
	}
	if e.share.unhosted {
		return false, errUnhosted
	}
	earlier := e.share.hosted
	if earlier != nil && earlier.Publishing() {
		return true, nil
	}
	// An earlier publication that publishes no more holds the control channel no more: the server it handed the folder over to took it,
	// which keeps this one from opening it while that server lives. An embedded server never becomes the subreaper of its program, so
	// it publishes without one.
	hosted, err := e.p.Server.Host(runCtx)
	if err != nil {
		return false, err
	}
	if earlier != nil {
		// The clients still attached to the earlier publication move to this one.
		earlier.Drop()
		e.share.closing.Go(earlier.Close)
	}
	e.share.hosted = hosted
	// A claim that lands after the first decision about the schedules decides again.
	e.p.rn.Schedules(e.scheduled(hosted.Publishing()))
	e.share.closing.Go(func() { e.handOver(runCtx, hosted) })
	return true, nil
}

// published tells the program that the server publishes its settings folder at address now, as kind says, and writes where it serves to
// the program's log writer.
func (e *Embedded) published(kind, address, text string) {
	log.Info().Str("address", address).Str("as", kind).Msg("The embedded icebath server publishes this settings folder")
	e.announce(address)
	e.out.post(Event{Kind: kind, Address: address, Text: text})
}

// unshared tells the program that the server serves only the program's own clients, and why. holder is the process that holds the
// folder, zero when none or unknown.
func (e *Embedded) unshared(holder int, text string) {
	e.out.post(Event{Kind: EventUnshared, PID: holder, Text: text})
}

// claim waits in the background, while this server serves its own sessions, for holder, the process that holds the settings folder while
// it closes or does not answer, to exit or stop serving, then publishes the folder. When another server takes the folder first, such as a
// standalone server that started, it waits for that one in turn. A holder of zero is any other embedded or standalone server of the
// folder. It waits as awaitHolder does, and ends when the server stops or settles its place again.
func (e *Embedded) claim(ctx context.Context, holder int) {
	watch, cancel := context.WithCancel(ctx)
	e.share.mu.Lock()
	if e.share.unhosted {
		e.share.mu.Unlock()
		cancel()
		return
	}
	prev := e.share.claiming
	e.share.claiming = cancel
	e.share.mu.Unlock()
	if prev != nil {
		prev()
	}
	e.share.closing.Go(func() {
		defer cancel()
		told := holder
		for {
			waited := e.awaitHolder(watch, holder)
			if watch.Err() != nil || e.hosts() {
				return
			}
			seen := client.Observe(watch, e.dir)
			switch {
			case watch.Err() != nil:
				return
			case seen.State == client.StateAbsent:
				hosting, err := e.publish(ctx, watch)
				switch {
				case hosting:
					address := e.Address()
					e.published(EventClaimed, address, "The process that held this settings folder is gone, so this program shares its "+
						"sessions with the other clients of this computer now at "+address+".")
					return
				case errors.Is(err, errUnhosted), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
					watch.Err() != nil:
					return
				case !errors.Is(err, server.ErrControlConflict):
					log.Warn().Err(err).Msg("Failed to share sessions with the other clients of this computer")
					return
				}
				// Another process took the folder at the same moment: wait for that one in turn.
				if holder = e.holderNow(watch); holder <= 0 {
					return
				}
			case waited && (seen.State == client.StateDraining || seen.Reason == client.ReasonControlTimeout):
				// Another holder closes or does not answer now: wait for that one in turn.
				holder = seen.Identity.PID
			case seen.State == client.StateReady, seen.State == client.StateHosted,
				seen.State == client.StateStarting && seen.Reason != client.ReasonControlTimeout:
				// A server that takes clients came up, or is coming up: wait for it to stop, then publish the folder.
				if seen.Identity.PID <= 0 || seen.Identity.PID == os.Getpid() || !e.registered(seen.Identity.PID) {
					log.Info().Str("state", seen.State).Int("holder", seen.Identity.PID).
						Msg("The embedded icebath server serves its own sessions without sharing them, as the folder's holder cannot be watched")
					return
				}
				holder = seen.Identity.PID
			default:
				// Something keeps the folder from this server for good, such as a holder it cannot reach, or one that is neither gone
				// nor registered as a process it could wait for.
				log.Info().Str("state", seen.State).Str("reason", seen.Reason).
					Msg("The embedded icebath server serves its own sessions without sharing them, as the folder's holder stays")
				return
			}
			if holder > 0 && holder != told {
				told = holder
				e.unshared(holder, "The icebath process "+strconv.Itoa(holder)+" holds this settings folder now, so this program goes "+
					"on serving its own sessions without sharing them until that process is gone.")
			}
		}
	})
}

// awaitHolder waits until holder exits or releases its registry entry, or any other embedded or standalone server of the settings folder
// does when holder is zero, or until ctx ends. A process releases its entry when it stops serving, which a program that runs an embedded
// server does while it goes on, as when it stops a dedicated server that took the folder over. It waits on the operating system's exit
// notification and on the registry's changes. It reports whether it waited for one: false means no such process is registered, so there
// is nothing to wait for.
func (e *Embedded) awaitHolder(ctx context.Context, holder int) bool {
	var holders []install.Process
	for _, process := range install.OfSettings(install.Processes(), e.dir) {
		if process.PID == os.Getpid() || process.Purpose != install.Embedded && process.Purpose != install.Server {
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
	// exited gets one value per holder whose wait ended, true when it exited. Its buffer lets each watcher end without a reader.
	exited := make(chan bool, len(holders))
	for _, process := range holders {
		go func() { exited <- process.Released(waiting, holderWait) }()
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

// unclaim ends the claim under way.
func (e *Embedded) unclaim() {
	e.share.mu.Lock()
	cancel := e.share.claiming
	e.share.claiming = nil
	e.share.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// handOver tells the program when a standalone server starting for the settings folder took the folder over from this server. New
// clients of this computer attach to that server from then on, while this server keeps serving its own sessions and the clients already
// attached to it until it stops, so no session it created turns read-only for them meanwhile. It ends when the publication closes or ctx
// ends.
func (e *Embedded) handOver(ctx context.Context, hosted *server.Hosted) {
	select {
	case <-ctx.Done():
		return
	case <-hosted.Closed():
		return
	case <-hosted.Yielded():
	}
	e.share.mu.Lock()
	if e.share.unhosted || e.share.hosted != hosted {
		e.share.mu.Unlock()
		return
	}
	// The schedules stay here only when the server that took over runs none.
	e.p.rn.Schedules(e.scheduled(hosted.SuccessorOffers(gateway.SessionsOnlyFeature)))
	e.share.mu.Unlock()
	// Publish the folder again, and claim the schedules back, once that very server exits or stops serving.
	e.share.closing.Go(func() { e.outlive(ctx, hosted) })
	successor := hosted.Successor()
	log.Info().Int("attached", hosted.Attached()).Int("server", successor).
		Msg("Handed this settings folder over to an icebath server that started for it")
	e.out.post(Event{Kind: EventYielded, PID: successor, Text: "An icebath server, process " + strconv.Itoa(successor) + ", started for " +
		"this settings folder, and new clients of this computer attach to it. This program keeps serving its own sessions and the " +
		"clients already attached to it until it stops."})
}

// outlive waits, as awaitHolder does, for the server that took the settings folder over from hosted to exit or stop serving, as a
// dedicated server a program stops while it goes on does, then publishes the folder again and takes its schedules back. A successor
// that never registered, such as one that failed while it started, is not waited for. When another server holds the folder by the time
// the successor is gone, outlive waits for that holder instead. It ends when ctx ends, when this server publishes again or stops
// sharing, or when hosted closes.
func (e *Embedded) outlive(ctx context.Context, hosted *server.Hosted) {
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
		waited := e.awaitHolder(watch, holder)
		e.share.mu.Lock()
		still := e.share.hosted == hosted && !e.share.unhosted
		e.share.mu.Unlock()
		if watch.Err() != nil || !still {
			return
		}
		seen := client.Observe(watch, e.dir)
		switch {
		case watch.Err() != nil:
			return
		case seen.State == client.StateAbsent:
			hosting, err := e.publish(ctx, watch)
			switch {
			case hosting:
				log.Info().Int("server", hosted.Successor()).
					Msg("The server that took this settings folder over stopped, so the embedded icebath server publishes it again")
				address := e.Address()
				e.published(EventHosting, address, "The icebath server that took this settings folder over stopped, so this program "+
					"shares its sessions with the other clients of this computer again at "+address+".")
			case errors.Is(err, errUnhosted), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
				watch.Err() != nil:
			case errors.Is(err, server.ErrControlConflict):
				// Another process claimed the folder at the same moment, so wait on that holder next.
				if next := e.holderNow(watch); next > 0 {
					holder = next
					continue
				}
			default:
				log.Warn().Err(err).Msg("Failed to publish this settings folder again after the server that took it over stopped")
			}
			return
		case seen.Identity.PID == os.Getpid():
			return
		case seen.Identity.PID > 0 && (seen.Identity.PID != holder || waited) && e.registered(seen.Identity.PID):
			// Wait on the holder there is now, after a wait that ran out or after another registered server took the folder.
			holder = seen.Identity.PID
		case seen.Identity.PID == 0 && waited:
			// Wait for any registered embedded or standalone server when the holder cannot be named.
			holder = 0
		default:
			// The holder is not a process of this settings folder this server can watch, so the folder stays with it.
			log.Info().Int("holder", seen.Identity.PID).Str("state", seen.State).Str("reason", seen.Reason).
				Msg("The embedded icebath server keeps its own sessions only, because the folder's holder cannot be watched")
			return
		}
	}
}

// holderNow returns the PID of the process that holds the control channel now, or 0 when it cannot be named or is this process.
func (e *Embedded) holderNow(ctx context.Context) int {
	seen := client.Observe(ctx, e.dir)
	if seen.Identity.PID == os.Getpid() {
		return 0
	}
	return seen.Identity.PID
}

// registered reports whether pid is another live embedded or standalone server of this settings folder.
func (e *Embedded) registered(pid int) bool {
	return slices.ContainsFunc(install.OfSettings(install.Processes(), e.dir), func(process install.Process) bool {
		return process.PID == pid && process.PID != os.Getpid() &&
			(process.Purpose == install.Embedded || process.Purpose == install.Server)
	})
}

// scheduled reports whether this server claims the schedules of its profiles when its place in the folder lets it: never as a
// sessions-only server.
func (e *Embedded) scheduled(lets bool) bool {
	return lets && !e.sessionsOnly
}

// localSchedules decides whether this server claims the schedules of its profiles: while it publishes the folder, after it handed the
// folder to a sessions-only server, or while no other host serves the folder. A yield or a claim that lands meanwhile decides again under
// the same lock.
func (e *Embedded) localSchedules(ctx context.Context) {
	e.share.mu.Lock()
	if e.share.unhosted {
		e.share.mu.Unlock()
		return
	}
	if hosted := e.share.hosted; hosted != nil {
		e.p.rn.Schedules(e.scheduled(hosted.Publishing() || hosted.SuccessorOffers(gateway.SessionsOnlyFeature)))
		e.share.mu.Unlock()
		return
	}
	e.share.mu.Unlock()

	alone := !e.otherLocalHost(ctx)
	e.share.mu.Lock()
	defer e.share.mu.Unlock()
	if e.share.unhosted {
		return
	}
	if hosted := e.share.hosted; hosted != nil {
		alone = hosted.Publishing() || hosted.SuccessorOffers(gateway.SessionsOnlyFeature)
	}
	e.p.rn.Schedules(e.scheduled(alone))
}

// otherLocalHost reports whether another live icebath process serves this settings folder right now.
func (e *Embedded) otherLocalHost(ctx context.Context) bool {
	seen := client.Observe(ctx, e.dir)
	if seen.Identity.PID == os.Getpid() {
		return false
	}
	switch seen.State {
	case client.StateReady, client.StateHosted, client.StateStarting:
		return true
	}
	return false
}

// leaveHost tells the clients attached to this server's publication that it stops hosting the folder, the moment the server starts to
// stop. They wait until this process finished closing, then one of them hosts the folder and the others attach to that one.
func (e *Embedded) leaveHost() {
	e.share.mu.Lock()
	e.share.unhosted = true
	hosted := e.share.hosted
	e.share.mu.Unlock()
	e.unclaim()
	if hosted != nil {
		hosted.Leave()
	}
}

// unhost drains the attached clients and stops the publication's listener while the stores, settings and logs are open, and returns what
// closes the control channel once the sessions and the process record have closed.
func (e *Embedded) unhost() func() {
	e.share.mu.Lock()
	e.share.unhosted = true
	hosted := e.share.hosted
	e.share.hosted = nil
	e.share.mu.Unlock()
	e.unclaim()
	if hosted != nil {
		hosted.Drain()
	}
	e.share.closing.Wait()
	if hosted == nil {
		return func() {}
	}
	return hosted.Close
}
