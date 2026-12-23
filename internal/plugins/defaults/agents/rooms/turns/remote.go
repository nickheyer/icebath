package turns

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Remote reply polling and dispatch retry intervals.
const (
	pollLeast   = 250 * time.Millisecond
	pollMost    = 2 * time.Second
	resendEvery = 5 * time.Second
)

// Deferral reason codes recorded for unreachable, unauthorized, or unconfirmed remote members.
const (
	// Remote host is unreachable.
	unreachableWhy = "member_unreachable"
	// Remote seat authorization failed and re-seating was rejected.
	unseatedWhy = "member_unseated"
	// Remote host responded, but the run did not stop within the grace period.
	unconfirmedWhy = "member_unavailable"
)

// Grant revocation batching and exponential backoff parameters.
const (
	revokesPerLook = 8
	revokeWait     = 3 * time.Second
	revokeFirst    = 5 * time.Second
	revokeMost     = time.Hour
)

// unseated aggregates per-peer errors encountered while re-authorizing a remote member seat.
type unseated struct {
	failures []error
}

// Error joins all peer failure messages.
func (u *unseated) Error() string {
	words := make([]string, len(u.failures))
	for i, failure := range u.failures {
		words[i] = failure.Error()
	}
	return strings.Join(words, " ")
}

// away reports whether every peer failure was a transient reachability error.
func (u *unseated) away() bool {
	for _, failure := range u.failures {
		if !unreachable(failure) {
			return false
		}
	}
	return len(u.failures) > 0
}

// outOfReach classifies a remote lookup error as unseatedWhy or unreachableWhy.
func outOfReach(err error) string {
	if refused, ok := errors.AsType[*unseated](err); ok && !refused.away() {
		return unseatedWhy
	}
	return unreachableWhy
}

// missing reports whether the remote host returned HTTP 404 for the run.
func missing(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && failure.Status == http.StatusNotFound
}

// relink re-invites a remote member across configured peers matching its endpoint URL and saves the refreshed link.
func (r *Runtime) relink(ctx context.Context, found room.Room, member room.Member) (room.Link, error) {
	if r.peers == nil || member.Peer == nil {
		return room.Link{}, &unseated{failures: []error{errors.New("No configured peer can reach this member, so it cannot be added.")}}
	}
	address, _, _ := strings.Cut(member.Peer.URL, "/p/")
	if address == "" {
		return room.Link{}, &unseated{failures: []error{fmt.Errorf("The peer URL for %s is unknown. Add its icebath instance as a peer "+
			"and re-create the room.", member.Answers())}}
	}
	located := r.peers.Find(address)
	// Try the original profile and peer that added the member first.
	for i, each := range located {
		if each.Profile == member.Peer.Via && each.Peer.Name == member.Peer.Name {
			located[0], located[i] = located[i], located[0]
			break
		}
	}
	spans, err := r.store.History(ctx, found.ID)
	if err != nil {
		return room.Link{}, err
	}
	var failures []error
	for _, each := range located {
		target, err := r.peers.Target(r.config.In(each.Profile), each.Peer.Name+"/"+member.Peer.Profile)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		invited, err := link.Invite(ctx, target, link.Invitation{Room: found.ID, Home: spans[0].Authority, Authority: found.Authority,
			Epoch: found.Epoch, Member: member.ID})
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if invited.Catalog.Installation != member.Peer.Installation {
			// Revoke the unused grant if the peer points to a different installation.
			if invited.Catalog.URL != "" {
				r.forgo(ctx, found.ID, member.ID, invited.Catalog.URL, invited.Grant)
			}
			failures = append(failures, fmt.Errorf("Peer %s points to a different icebath instance than %s.", target, member.Answers()))
			continue
		}
		if invited.Catalog.URL == "" {
			failures = append(failures, errors.New(invited.Catalog.Unreachable()))
			continue
		}
		catalog, err := json.Marshal(invited.Catalog)
		if err != nil {
			r.forgo(ctx, found.ID, member.ID, invited.Catalog.URL, invited.Grant)
			return room.Link{}, err
		}
		scope := link.Claims{Room: found.ID, Home: spans[0].Authority, Authority: found.Authority, Epoch: found.Epoch, Member: member.ID,
			Installation: invited.Catalog.Installation, Profile: invited.Profile}.Scope()
		kept := room.Link{Room: found.ID, Member: member.ID, URL: invited.Catalog.URL, Profile: invited.Profile, Scope: scope,
			Grant: invited.Grant, Catalog: string(catalog), Status: room.LinkReady}
		if err := r.store.SaveLink(ctx, kept); err != nil {
			r.forgo(ctx, found.ID, member.ID, invited.Catalog.URL, invited.Grant)
			return room.Link{}, err
		}
		log.Info().Str("room", found.ID).Str("member", member.ID).Str("peer", target.String()).Msg("Re-authorized remote room member")
		return kept, nil
	}
	if len(failures) == 0 {
		failures = append(failures, fmt.Errorf("No local profile has a peer configured at %s for %s. Add the peer with its key "+
			"to re-authorize the member.", address, member.Answers()))
	}
	return room.Link{}, &unseated{failures: failures}
}

// env returns the config for the profile that added member, or the root config as fallback.
func (r *Runtime) env(member room.Member) *config.Config {
	if member.Peer != nil && member.Peer.Via != "" && r.config.Exists(member.Peer.Via) {
		return r.config.In(member.Peer.Via)
	}
	return r.config
}

// reach returns a valid Seat and catalog for a remote member, re-linking or refreshing its grant if needed.
func (r *Runtime) reach(ctx context.Context, found room.Room, member room.Member) (link.Seat, link.Catalog, error) {
	kept, ok, err := r.store.Link(ctx, found.ID, member.ID)
	if err != nil {
		return link.Seat{}, link.Catalog{}, err
	}
	if !ok || kept.Status == room.LinkReauthorize || link.Spent(kept.Grant, time.Now()) {
		if kept, err = r.relink(ctx, found, member); err != nil {
			return link.Seat{}, link.Catalog{}, err
		}
	}
	seat := link.Seat{URL: kept.URL, Grant: kept.Grant, Env: r.env(member).Getenv}
	var catalog link.Catalog
	if err := json.Unmarshal([]byte(kept.Catalog), &catalog); err != nil {
		return link.Seat{}, link.Catalog{}, err
	}
	if !link.Due(kept.Grant, time.Now()) {
		return seat, catalog, nil
	}
	renewed, err := seat.Refresh(ctx)
	switch {
	case link.Reauthorize(err):
		if kept, err = r.relink(ctx, found, member); err != nil {
			return link.Seat{}, link.Catalog{}, err
		}
		seat.URL, seat.Grant = kept.URL, kept.Grant
		return seat, catalog, json.Unmarshal([]byte(kept.Catalog), &catalog)
	case err != nil:
		return link.Seat{}, link.Catalog{}, err
	case renewed.Catalog.Policy.Digest != catalog.Policy.Digest:
		r.mark(ctx, found.ID, member.ID, room.LinkReauthorize, "Remote profile permissions changed.")
		return link.Seat{}, link.Catalog{}, errors.New("Remote member permissions changed; re-authorizing.")
	}
	adopted, err := json.Marshal(renewed.Catalog)
	if err != nil {
		r.forgo(ctx, found.ID, member.ID, renewed.Catalog.URL, renewed.Grant)
		return link.Seat{}, link.Catalog{}, err
	}
	kept.Grant, kept.Catalog, kept.URL, kept.Status, kept.Error = renewed.Grant, string(adopted), renewed.Catalog.URL, room.LinkReady, ""
	if err := r.store.SaveLink(ctx, kept); err != nil {
		r.forgo(ctx, found.ID, member.ID, renewed.Catalog.URL, renewed.Grant)
		return link.Seat{}, link.Catalog{}, err
	}
	seat.URL, seat.Grant = kept.URL, kept.Grant
	return seat, renewed.Catalog, nil
}

// Forgo ensures an unused seat grant is revoked: held while the room lives, queued immediately if disbanded, or sent inline if the queue is full.
func (r *Runtime) Forgo(ctx context.Context, id, member, address, grant string) error {
	expires := room.HardExpiry(grant, time.Now())
	err := r.store.HoldRevoke(ctx, id, member, address, grant, expires)
	if errors.Is(err, room.ErrNoRoom) {
		err = r.store.OweRevoke(ctx, id, member, address, grant, expires)
	}
	if !errors.Is(err, room.ErrOwedFull) {
		if err == nil {
			r.signal()
		}
		return err
	}
	call, cancel := context.WithTimeout(ctx, revokeWait)
	defer cancel()
	if failed := (link.Seat{URL: address, Grant: grant, Env: r.config.Getenv}).Revoke(call); !revokeLanded(failed) {
		return fmt.Errorf("Failed to queue grant revocation for member %s in room %s (revocation queue is full), and immediate revocation "+
			"failed: %s", member, id, strs.Full(failed.Error()))
	}
	return nil
}

// revokeLanded reports whether a peer accepted revocation or rejected the grant as expired/unauthorized.
func revokeLanded(err error) bool {
	if err == nil {
		return true
	}
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && (failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden) &&
		(failure.Code == link.CodeGrant || failure.Code == link.CodeReauthorize)
}

// revokeDelay computes exponential backoff for failed revocation attempts, capped at revokeMost.
func revokeDelay(attempts int) time.Duration {
	return min(revokeMost, revokeFirst<<min(max(attempts, 0), 20))
}

// forgo calls Forgo and logs any error when the caller cannot recover further.
func (r *Runtime) forgo(ctx context.Context, id, member, address, grant string) {
	if err := r.Forgo(ctx, id, member, address, grant); err != nil {
		r.troubled(ctx, err, "Failed to schedule grant revocation for remote seat")
	}
}

// Revoking wakes the runtime loop to send pending grant revocations immediately.
func (r *Runtime) Revoking() {
	r.signal()
}

// revokeOwed sends up to revokesPerLook due grant revocations in parallel, retrying failures with exponential backoff.
func (r *Runtime) revokeOwed(ctx context.Context) {
	if r.stopping() {
		return
	}
	due, err := r.store.DueRevokes(ctx, revokesPerLook)
	if err != nil {
		r.troubled(ctx, err, "Failed to read due grant revocations")
		return
	}
	var group sync.WaitGroup
	for _, owed := range due {
		group.Go(func() { r.revoke(ctx, owed) })
	}
	group.Wait()
	if len(due) == revokesPerLook && ctx.Err() == nil {
		r.signal()
	}
}

// revoke sends one revocation request and settles or reschedules it in the store.
func (r *Runtime) revoke(ctx context.Context, owed room.Owed) bool {
	call, cancel := context.WithTimeout(ctx, revokeWait)
	defer cancel()
	err := link.Seat{URL: owed.URL, Grant: owed.Grant, Env: r.config.Getenv}.Revoke(call)
	landed := revokeLanded(err)
	var retry time.Time
	if !landed {
		if ctx.Err() != nil {
			return false
		}
		retry = time.Now().Add(revokeDelay(owed.Attempts))
		log.Info().Str("room", owed.Room).Str("member", owed.Member).Str("grant", owed.Digest).Int("attempts", owed.Attempts+1).
			Time("retry", retry).Err(err).Msg("Remote grant revocation failed; will retry")
	}
	if err := r.store.SettleRevoke(ctx, owed.Room, owed.Member, owed.Digest, retry); err != nil {
		r.troubled(ctx, err, "Failed to settle grant revocation state")
		return false
	}
	return landed
}

// revokeEach runs send across n items with bounded concurrency revokesPerLook and returns the count of failures.
func revokeEach(n int, send func(i int) bool) int {
	landed := make([]bool, n)
	slots := make(chan struct{}, revokesPerLook)
	var group sync.WaitGroup
	for i := range n {
		slots <- struct{}{}
		group.Go(func() {
			defer func() { <-slots }()
			landed[i] = send(i)
		})
	}
	group.Wait()
	missed := 0
	for _, ok := range landed {
		if !ok {
			missed++
		}
	}
	return missed
}

// Retained immediately sends all held revocations for room id, returning the count of failures.
// Failed revocations remain held until room links are retired, at which point they become due for background retry.
func (r *Runtime) Retained(ctx context.Context, id string) (int, error) {
	held, err := r.store.HeldRevokes(ctx, id)
	if err != nil {
		return 0, err
	}
	return revokeEach(len(held), func(i int) bool {
		return r.revoke(ctx, held[i])
	}), nil
}

// Recall revokes all held grants and active links for a room no longer hosted locally, queuing any failures as owed revocations.
// Refuses rooms still hosted by this instance.
func (r *Runtime) Recall(ctx context.Context, id string) error {
	authority, err := r.store.Authority(ctx)
	if err != nil {
		return err
	}
	members := map[string]room.Member{}
	found, err := r.store.Room(ctx, id, true)
	switch {
	case err == nil && found.Authority == authority:
		return fmt.Errorf("Room %s is hosted locally, so its remote member seats remain active.", id)
	case err == nil:
		for _, member := range found.Members {
			members[member.ID] = member
		}
	case !errors.Is(err, room.ErrNoRoom) && !errors.Is(err, room.ErrExpired):
		return err
	}
	missed, err := r.Retained(ctx, id)
	if err != nil {
		return err
	}
	links, err := r.store.Links(ctx, id)
	if err != nil {
		return err
	}
	missed += revokeEach(len(links), func(i int) bool {
		kept := links[i]
		call, cancel := context.WithTimeout(ctx, revokeWait)
		defer cancel()
		failed := link.Seat{URL: kept.URL, Grant: kept.Grant, Env: r.env(members[kept.Member]).Getenv}.Revoke(call)
		if revokeLanded(failed) {
			return true
		}
		log.Info().Str("room", id).Str("member", kept.Member).Str("grant", room.GrantDigest(kept.Grant)).Err(failed).
			Msg("Remote seat grant revocation failed; queuing as owed")
		return false
	})
	settled := context.WithoutCancel(ctx)
	if missed == 0 {
		gone, err := r.store.DeleteLinks(settled, id)
		if err != nil {
			return err
		}
		if gone > 0 {
			log.Info().Str("room", id).Int("links", gone).Msg("Revoked remote seats for demoted room")
		}
		return nil
	}
	if _, err := r.store.RetireLinks(settled, id, true, nil); err != nil {
		return err
	}
	log.Info().Str("room", id).Int("unrevoked", missed).
		Msg("Queued unrevoked remote seat grants for background retry")
	r.signal()
	return nil
}

// mark updates a remote member link's status and error note, logging any store failure.
func (r *Runtime) mark(ctx context.Context, id, member, status, why string) {
	if _, err := r.store.MarkLink(ctx, id, member, status, why); err != nil {
		r.troubled(ctx, err, "Failed to update remote member link status")
	}
}

// failedAt maps a remote reachability or seating error to the appropriate link status on the member link.
func (r *Runtime) failedAt(ctx context.Context, id, member string, err error) {
	refused, seating := errors.AsType[*unseated](err)
	switch {
	case seating && refused.away():
		r.mark(ctx, id, member, room.LinkUnavailable, strs.Full(err.Error()))
	case seating:
		r.mark(ctx, id, member, room.LinkReauthorize, strs.Full(err.Error()))
	case link.Reauthorize(err):
		r.mark(ctx, id, member, room.LinkReauthorize, strs.Full(err.Error()))
	case unreachable(err):
		r.mark(ctx, id, member, room.LinkUnavailable, strs.Full(err.Error()))
	}
}

// unreachable reports whether err is a retryable peer transport error.
func unreachable(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && failure.Retryable()
}

// ambiguous reports whether an HTTP request was sent and may have been accepted despite no clear response.
func ambiguous(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && failure.Code != "busy" && failure.Sent && (failure.Status == 0 || failure.Status >= 500)
}

// dispatch constructs a remote task dispatch payload along with any attached file bytes.
func (r *Runtime) dispatch(ctx context.Context, found room.Room, member room.Member, task room.Task, generation int64,
	catalog link.Catalog) (link.Dispatch, [][]byte, error) {
	spans, err := r.store.History(ctx, found.ID)
	if err != nil {
		return link.Dispatch{}, nil, err
	}
	out := link.Dispatch{Version: link.Version, Room: found.ID, Name: found.Name, Home: spans[0].Authority, Authority: found.Authority,
		Epoch: found.Epoch, Member: member.ID, Installation: member.Peer.Installation, Profile: member.Peer.Profile, Task: task.Task,
		Generation: generation, Source: task.Work.Source, Prompt: task.Work.Prompt, PromptDigest: link.PromptDigest(task.Work.Prompt),
		Instructions: policy.Instructions(found, member), Catalog: catalog.Digest, Policy: catalog.Policy.Digest}
	var data [][]byte
	if len(task.Work.Files) > 0 && !catalog.Files {
		return link.Dispatch{}, nil, fmt.Errorf("Remote host for %s does not accept attachments (reply has %s).", member.Answers(),
			strs.Count(len(task.Work.Files), "file"))
	}
	for _, bound := range task.Work.Files {
		kept, bytes, err := r.store.Fetch(ctx, found.ID, bound.ID, member.ID)
		if err != nil {
			return link.Dispatch{}, nil, err
		}
		sum := sha256.Sum256(bytes)
		out.Files = append(out.Files, link.Handed{Name: kept.Name, Kind: kept.Kind, Mime: kept.Mime, Size: kept.Size,
			SHA256: hex.EncodeToString(sum[:])})
		data = append(data, bytes)
	}
	return out, data, nil
}

// remote dispatches a reply task to a remote peer, uploads attachments, records the run receipt, and traces execution.
func (w *worker) remote(ctx context.Context, a *attempt) {
	r := w.runtime
	seat, catalog, err := r.reach(ctx, a.found, a.member)
	if err != nil {
		r.failedAt(ctx, a.found.ID, a.member.ID, err)
		w.unsent(ctx, a, err)
		return
	}
	if a.try.Generation > 1 && w.resumed(ctx, a, seat) {
		return
	}
	dispatch, data, err := r.dispatch(ctx, a.found, a.member, a.task, a.try.Generation, catalog)
	if err != nil {
		w.unsent(ctx, a, err)
		return
	}
	for i, file := range dispatch.Files {
		if err := seat.Send(ctx, file, data[i]); err != nil {
			r.failedAt(ctx, a.found.ID, a.member.ID, err)
			w.unsent(ctx, a, err)
			return
		}
	}
	admitted, err := seat.Dispatch(ctx, dispatch)
	if failure, ok := errors.AsType[*peers.Failure](err); ok && failure.Code == link.CodeCatalog {
		// Refresh the link catalog if policy digest still matches.
		if fresh, probed := seat.Probe(ctx); probed == nil && fresh.Policy.Digest == catalog.Policy.Digest {
			if kept, ok, _ := r.store.Link(ctx, a.found.ID, a.member.ID); ok {
				encoded, _ := json.Marshal(fresh)
				kept.Catalog, kept.URL = string(encoded), fresh.URL
				if err := r.store.SaveLink(ctx, kept); err == nil {
					seat.URL, dispatch.Catalog = fresh.URL, fresh.Digest
					admitted, err = seat.Dispatch(ctx, dispatch)
				}
			}
		}
	}
	// Retry ambiguous dispatches idempotently until resolved, lease is lost, or a stop is requested.
	for err != nil && ambiguous(err) && !w.lost && !r.stopping() {
		if !w.resend(ctx, a) {
			break
		}
		admitted, err = seat.Dispatch(ctx, dispatch)
	}
	if err != nil {
		r.failedAt(ctx, a.found.ID, a.member.ID, err)
		if ambiguous(err) {
			// Leave the attempt running so a future lease holder can look it up via the dispatch key.
			a.abandon()
			a.finish()
			return
		}
		w.unsent(ctx, a, err)
		return
	}
	r.mark(ctx, a.found.ID, a.member.ID, room.LinkReady, "")
	receipt, err := r.store.SaveReceipt(ctx, room.Receipt{Room: a.found.ID, Task: a.task.Task, Generation: a.try.Generation, Member: a.member.ID,
		Authority: a.found.Authority, Epoch: a.found.Epoch, Installation: a.member.Peer.Installation, Profile: a.member.Peer.Profile,
		Run: admitted.Run})
	if err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "Failed to save remote reply receipt")
	}
	if receipt.Run == "" {
		receipt.Run = admitted.Run
	}
	r.mu.Lock()
	delete(r.backoff, a.found.ID)
	r.mu.Unlock()
	log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
		Str("run", receipt.Run).Msg("Remote member reply started")
	w.trace(ctx, a, seat, receipt.Run)
}

// unsent handles a remote dispatch failure by requeuing transient errors with backoff or deferring permanent errors.
func (w *worker) unsent(ctx context.Context, a *attempt, cause error) {
	r := w.runtime
	defer a.finish()
	refused, seating := errors.AsType[*unseated](cause)
	if seating && refused.away() || !seating && (unreachable(cause) || link.Reauthorize(cause)) || errors.Is(cause, room.ErrBusy) {
		w.wait(r.backOff(a.found.ID))
		if w.land(ctx, func() error {
			_, err := r.store.RequeueRunning(ctx, a.try)
			return err
		}) {
			log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Err(cause).
				Msg("Requeued remote member reply while peer is unreachable")
		}
		return
	}
	why := strs.Fit(strs.Full(cause.Error()), maxReason, "...")
	if seating {
		why = unseatedWhy
	}
	if w.land(ctx, func() error {
		_, err := r.store.DeferRunning(ctx, a.try, why)
		return err
	}) {
		log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Err(cause).Msg("Failed to dispatch remote member reply")
	}
}

// putOff defers a traced remote attempt when its host becomes unreachable or unseated past the grace period.
func (w *worker) putOff(ctx context.Context, a *attempt, why string, cause error) {
	r := w.runtime
	defer a.finish()
	if w.lost || a.left() {
		a.abandon()
		return
	}
	if w.land(ctx, func() error {
		_, err := r.store.DeferRunning(ctx, a.try, why)
		return err
	}) {
		log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).Err(cause).
			Msg("Deferred remote member reply because its run status could not be polled")
	}
}

// receipt stores the run ID mapping for a remote attempt, logging any store error.
func (w *worker) receipt(ctx context.Context, a *attempt, run string) {
	r := w.runtime
	_, err := r.store.SaveReceipt(ctx, room.Receipt{Room: a.found.ID, Task: a.task.Task, Generation: a.try.Generation, Member: a.member.ID,
		Authority: a.found.Authority, Epoch: a.found.Epoch, Installation: a.member.Peer.Installation, Profile: a.member.Peer.Profile,
		Run: run})
	if err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "Failed to save remote reply receipt")
	}
}

// resumed checks whether a prior generation's remote run is still active or already settled, adopting it to avoid duplicate replies.
func (w *worker) resumed(ctx context.Context, a *attempt, seat link.Seat) bool {
	r := w.runtime
	earlier, noted, err := r.store.Receipt(ctx, a.found.ID, a.task.Task, a.try.Generation-1)
	if err != nil {
		w.unsent(ctx, a, err)
		return true
	}
	var standing link.Standing
	run := earlier.Run
	if noted {
		if standing, err = seat.Status(ctx, run); missing(err) {
			r.unnoted(ctx, earlier)
		}
	} else {
		var took bool
		standing, took, err = seat.Try(ctx, a.task.Task, a.try.Generation-1)
		if err == nil && (!took || standing.Run == "") {
			return false
		}
		run = standing.Run
	}
	switch {
	case err != nil && unreachable(err):
		r.failedAt(ctx, a.found.ID, a.member.ID, err)
		if run != "" {
			w.receipt(ctx, a, run)
		}
		w.unsent(ctx, a, err)
		return true
	case err != nil:
		if !link.Reauthorize(err) && !missing(err) {
			log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Err(err).
				Msg("Failed to read prior remote reply run; dispatching new attempt")
		}
		return false
	case standing.Over() && (standing.Status == room.GuestCancelled || cutOff(standing)):
		return false
	}
	earlier.Run = run
	w.receipt(ctx, a, earlier.Run)
	if w.lost {
		a.abandon()
		a.finish()
		return true
	}
	r.mark(ctx, a.found.ID, a.member.ID, room.LinkReady, "")
	r.mu.Lock()
	delete(r.backoff, a.found.ID)
	r.mu.Unlock()
	log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
		Str("run", earlier.Run).Msg("Adopted remote run from earlier attempt")
	if standing.Over() {
		w.settleRemote(ctx, a, standing, seat)
		return true
	}
	w.trace(ctx, a, seat, earlier.Run)
	return true
}

// cutOff reports whether the remote run halted due to shutdown, profile move, or interruption rather than task action.
func cutOff(standing link.Standing) bool {
	return standing.Halt == runner.HaltShutdown || standing.Halt == runner.HaltProfile || standing.Halt == runner.HaltSession ||
		standing.Halt == runner.HaltPaused || standing.Halt == runner.HaltCut
}

// resend waits resendEvery before an ambiguous dispatch is sent again. It reports false, so the dispatch is left for recovery, once
// ctx ends, the lease is lost, or the room asks the attempt to stop, and it wakes for a stop as soon as one is written.
func (w *worker) resend(ctx context.Context, a *attempt) bool {
	r := w.runtime
	timer := time.NewTimer(resendEvery)
	defer timer.Stop()
	for {
		// Take the change signal before reading so a stop written during the read wakes the wait.
		changes := r.store.Changes()
		if task, read := r.store.Task(ctx, a.task.Identity); read == nil && task.Status == room.Stopping {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return w.renew(ctx)
		case <-a.changed:
		case <-changes:
		}
		if !w.renew(ctx) {
			return false
		}
	}
}

// await waits up to delay before the next request to a remote member's icebath. It wakes early when the room asks the attempt to stop,
// and when the rooms database changes (a stop request or an approval answer to relay) once pollLeast has passed, so the peer is never
// asked more often than that. It reports false once ctx ends.
func (w *worker) await(ctx context.Context, a *attempt, delay time.Duration) bool {
	changes := w.runtime.store.Changes()
	floor := time.NewTimer(min(pollLeast, delay))
	defer floor.Stop()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	early, changed := false, false
	for {
		select {
		case <-ctx.Done():
			return false
		case <-a.changed:
			return true
		case <-timer.C:
			return true
		case <-changes:
			if early {
				return true
			}
			changed, changes = true, nil
		case <-floor.C:
			if changed {
				return true
			}
			early = true
		}
	}
}

// trace polls a remote run until completion, relaying stops and approval prompts while re-authorizing expired seats as needed.
func (w *worker) trace(ctx context.Context, a *attempt, seat link.Seat, run string) {
	r := w.runtime
	a.elsewhere = "peer-run:" + run
	wait := pollLeast
	stopped := false
	var last link.Standing
	// Timestamp when status polling started failing; zero while healthy.
	var failing time.Time
	for {
		if a.left() || w.lost || r.stopping() {
			a.abandon()
			a.finish()
			return
		}
		if !w.renew(ctx) {
			continue
		}
		task, err := r.store.Task(ctx, a.task.Identity)
		switch {
		case err != nil && moved(err):
			w.lost = true
			continue
		case err == nil && (task.Generation != a.try.Generation || task.Status != room.Running && task.Status != room.Stopping):
			w.lost = true
			continue
		case err == nil && task.Status == room.Stopping && !stopped:
			if _, err := seat.Stop(ctx, run, stopWhy); err == nil {
				stopped = true
			}
		}
		standing, err := seat.Status(ctx, run)
		if err != nil {
			r.failedAt(ctx, a.found.ID, a.member.ID, err)
			if link.Reauthorize(err) {
				kept, relinked := r.relink(ctx, a.found, a.member)
				if relinked == nil {
					seat.URL, seat.Grant, failing = kept.URL, kept.Grant, time.Time{}
					continue
				}
				r.failedAt(ctx, a.found.ID, a.member.ID, relinked)
				// Defer immediately if re-authorization was explicitly rejected.
				if outOfReach(relinked) == unseatedWhy {
					w.putOff(ctx, a, unseatedWhy, relinked)
					return
				}
				err = relinked
			}
			if failing.IsZero() {
				failing = time.Now()
			}
			if time.Since(failing) >= r.grace {
				w.putOff(ctx, a, outOfReach(err), err)
				return
			}
			if !w.await(ctx, a, wait) {
				a.abandon()
				a.finish()
				return
			}
			wait = min(wait*2, pollMost)
			continue
		}
		failing = time.Time{}
		tool := strings.TrimSpace(strs.Head(room.SharedTool(standing.Tool), room.MaxToolName))
		a.mu.Lock()
		budged := a.far != tool
		a.far, a.farAt = tool, standing.Progressed
		a.mu.Unlock()
		if budged {
			r.budge()
		}
		if standing.Over() {
			w.settleRemote(ctx, a, standing, seat)
			return
		}
		w.relay(ctx, a, seat, run, standing)
		if standing.Status == last.Status && len(standing.Approvals) == len(last.Approvals) {
			wait = min(wait*2, pollMost)
		} else {
			wait = pollLeast
		}
		last = standing
		if !w.await(ctx, a, wait) {
			a.abandon()
			a.finish()
			return
		}
	}
}

// relay syncs remote approval prompts with the room store and forwards user answers to the remote run.
func (w *worker) relay(ctx context.Context, a *attempt, seat link.Seat, run string, standing link.Standing) {
	r := w.runtime
	var prompts []runner.Approval
	for _, ask := range standing.Approvals {
		var choices []runner.Choice
		for _, choice := range ask.Choices {
			choices = append(choices, runner.Choice{Value: choice})
		}
		prompts = append(prompts, runner.Approval{ID: ask.ID, Command: ask.Command, Reason: ask.Reason, Title: ask.Title, Choices: choices,
			Deadline: ask.Deadline})
	}
	if !w.shown(ctx, a, prompts) || a.asked == "" || w.lost {
		return
	}
	waiting, err := r.store.Waiting(ctx, a.found.ID)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to read pending room approvals")
		}
		return
	}
	for _, ask := range waiting {
		if ask.Member != a.member.ID || ask.Task != a.task.Task || ask.Generation != a.try.Generation || ask.Request != a.asked ||
			ask.Choice == "" {
			continue
		}
		if err := seat.Approve(ctx, run, ask.Request, ask.Choice); err != nil && !errors.Is(err, room.ErrNoAsk) {
			if failure, ok := errors.AsType[*peers.Failure](err); !ok || failure.Status != 404 {
				r.troubled(ctx, err, "Failed to send approval answer to remote host")
				return
			}
		}
		if w.took(ctx, ask) {
			a.asked = ""
		}
	}
}

// judgeRemote maps a completed remote run's status to a local task verdict, pulling shared files into the room.
func (r *Runtime) judgeRemote(ctx context.Context, found room.Room, member room.Member, task room.Task, standing link.Standing,
	seat link.Seat) (verdict, error) {
	cut := cutOff(standing)
	switch {
	case cut && task.Generation >= cutTries:
		return verdict{off: cutWhy}, nil
	case cut:
		return verdict{again: true}, nil
	case standing.Status == room.GuestCancelled:
		return failure(strs.Filled(standing.Error, "The reply was stopped on the remote host."), "", 0), nil
	case standing.Status == room.GuestFailed:
		return failure(standing.Error, standing.Cause, 0), nil
	}
	text, shared, err := r.pulled(ctx, found, member, task, standing, seat)
	if err != nil {
		return verdict{}, err
	}
	truncated := len(text) > policy.MaxTextBytes
	if len(text) > 2*policy.MaxTextBytes {
		text = strings.ToValidUTF8(text[:2*policy.MaxTextBytes], "")
	}
	tools, omitted := room.KeptTools(standing.Tools, standing.Omitted)
	return verdict{outcome: room.Settled, result: room.Result{Text: text, Files: shared, Truncated: truncated, Tools: tools,
		Omitted: omitted}}, nil
}

// pulled downloads files shared by a remote reply into the room store, appending failure notes for rejected files.
func (r *Runtime) pulled(ctx context.Context, found room.Room, member room.Member, task room.Task, standing link.Standing,
	seat link.Seat) (string, []room.File, error) {
	text, notes := standing.Output, []string{}
	if len(standing.Files) == 0 {
		return text, nil, nil
	}
	var kept []string
	for i, listed := range standing.Files {
		if i >= room.MaxMessageFiles {
			notes = append(notes, fmt.Sprintf("[%s was not shared; a message accepts at most %d files.]", listed.Name, room.MaxMessageFiles))
			continue
		}
		data, err := seat.Pull(ctx, listed)
		if err != nil {
			if unreachable(err) || link.Reauthorize(err) {
				return "", nil, err
			}
			notes = append(notes, "["+listed.Name+" could not be shared: "+strs.Full(err.Error())+"]")
			continue
		}
		file, err := r.store.Put(ctx, room.Upload{Room: found.ID, ID: "peer." + standing.Run + "." + strconv.Itoa(i), Name: listed.Name,
			Mime: listed.Mime, Data: data})
		switch {
		case errors.Is(err, room.ErrFile):
			notes = append(notes, "["+listed.Name+" could not be shared: "+err.Error()+"]")
			continue
		case err != nil:
			return "", nil, err
		}
		kept = append(kept, file.ID)
	}
	var shared []room.File
	if len(kept) > 0 {
		committed, err := r.store.Commit(ctx, room.Commit{Room: found.ID, Event: policy.ReplyID(task), Files: kept, Shown: true})
		switch {
		case errors.Is(err, room.ErrFile):
			notes = append(notes, "[Reply files could not be shared: "+err.Error()+"]")
		case err != nil:
			return "", nil, err
		default:
			shared = committed
		}
	}
	if len(notes) > 0 {
		text = strings.TrimSpace(text + "\n\n" + strings.Join(notes, "\n"))
	}
	return text, shared, nil
}

// settleRemote records the final outcome of a completed remote attempt in the store.
func (w *worker) settleRemote(ctx context.Context, a *attempt, standing link.Standing, seat link.Seat) {
	r := w.runtime
	defer a.finish()
	if w.lost || a.left() {
		a.abandon()
		return
	}
	var ruled verdict
	judged := false
	how := ""
	landed := w.land(ctx, func() error {
		task, err := r.store.Task(ctx, a.task.Identity)
		if err != nil {
			return err
		}
		stopping := task.Status == room.Stopping && task.Generation == a.try.Generation
		if stopping && standing.Status == room.GuestCancelled {
			how = room.Cancelled
			_, err = r.store.CompleteStop(ctx, a.task.Identity, task.Cancel, task.Cancels)
			return err
		}
		if !judged {
			if ruled, err = r.judgeRemote(ctx, a.found, a.member, a.task, standing, seat); err != nil {
				if unreachable(err) {
					r.failedAt(ctx, a.found.ID, a.member.ID, err)
				}
				return err
			}
			judged = true
		}
		switch {
		case stopping:
			how = ruled.outcome
			_, err = r.store.SettleStopping(ctx, a.task.Identity, w.lease, a.try.Generation, task.Cancels, "settle:"+standing.Run,
				cmp.Or(ruled.outcome, room.Failed), ruled.result)
		case ruled.again:
			how = room.Queued
			_, err = r.store.RequeueRunning(ctx, a.try)
		case ruled.off != "":
			how = room.Deferred
			_, err = r.store.DeferRunning(ctx, a.try, ruled.off)
		default:
			how = ruled.outcome
			_, err = r.store.Settle(ctx, a.try, "settle:"+standing.Run, ruled.outcome, ruled.result)
		}
		if errors.Is(err, room.ErrInvalid) && ruled.outcome == room.Settled {
			ruled = failure(strs.Full(err.Error()), "", 0)
			return errors.New("Failed to store reply; recording as failed.")
		}
		return err
	})
	if landed {
		log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
			Str("run", standing.Run).Str("came", how).Msg("Remote member reply finished")
	}
}

// standing looks up the current remote run status by receipt or task/generation, returning false if no run was started.
func (r *Runtime) standing(ctx context.Context, found room.Room, member room.Member, task room.Task) (link.Seat, link.Standing, bool,
	error) {
	seat, _, err := r.reach(ctx, found, member)
	if err != nil {
		return link.Seat{}, link.Standing{}, false, err
	}
	receipt, ok, err := r.store.Receipt(ctx, found.ID, task.Task, task.Generation)
	if err != nil {
		return link.Seat{}, link.Standing{}, false, err
	}
	if ok {
		standing, err := seat.Status(ctx, receipt.Run)
		if missing(err) {
			r.unnoted(ctx, receipt)
		}
		return seat, standing, err == nil, err
	}
	standing, took, err := seat.Try(ctx, task.Task, task.Generation)
	if err != nil || !took {
		return seat, link.Standing{}, false, err
	}
	if _, err := r.store.SaveReceipt(ctx, room.Receipt{Room: found.ID, Task: task.Task, Generation: task.Generation, Member: member.ID,
		Authority: found.Authority, Epoch: found.Epoch, Installation: member.Peer.Installation, Profile: member.Peer.Profile,
		Run: standing.Run}); err != nil {
		return link.Seat{}, link.Standing{}, false, err
	}
	return seat, standing, true, nil
}

// unnoted deletes a stale run receipt when the remote host reports 404.
func (r *Runtime) unnoted(ctx context.Context, receipt room.Receipt) {
	if _, err := r.store.DropReceipt(ctx, receipt); err != nil {
		r.troubled(ctx, err, "Failed to delete stale remote run receipt")
	}
}

// interruptRemote asynchronously requests the remote host to stop the run for a task attempt.
func (r *Runtime) interruptRemote(found room.Room, member room.Member, task room.Task, why string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		receipt, ok, err := r.store.Receipt(ctx, found.ID, task.Task, task.Generation)
		if err != nil || !ok {
			return
		}
		seat, _, err := r.reach(ctx, found, member)
		if err != nil {
			return
		}
		if _, err := seat.Stop(ctx, receipt.Run, why); err != nil {
			log.Debug().Str("room", found.ID).Str("member", member.ID).Err(err).Msg("Failed to request remote reply stop")
		}
	}()
}

// stopRemote drives a stopping remote task to completion, deferring after grace if unconfirmed or unreachable.
func (w *worker) stopRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	seat, standing, took, err := r.standing(ctx, found, member, task)
	if err != nil {
		r.failedAt(ctx, found.ID, member.ID, err)
		if !link.Reauthorize(err) && !missing(err) {
			return w.unconfirmed(ctx, found, task, outOfReach(err))
		}
		// Seat or run is gone on the remote host, so no remote run remains active.
		took = false
	}
	if took && !standing.Over() {
		why := unconfirmedWhy
		if _, err := seat.Stop(ctx, standing.Run, stopWhy); err != nil {
			r.failedAt(ctx, found.ID, member.ID, err)
			if unreachable(err) {
				why = outOfReach(err)
			}
		}
		return w.unconfirmed(ctx, found, task, why)
	}
	how := room.Cancelled
	move := func() error {
		_, err := r.store.CompleteStop(ctx, task.Identity, task.Cancel, task.Cancels)
		return err
	}
	if took && standing.Status != room.GuestCancelled {
		ruled, err := r.judgeRemote(ctx, found, member, task, standing, seat)
		if err != nil {
			r.failedAt(ctx, found.ID, member.ID, err)
			// Defer file pulls on transient reachability errors; re-authorization errors block until next poll.
			if unreachable(err) {
				return w.unconfirmed(ctx, found, task, outOfReach(err))
			}
			w.blocked = true
			return false
		}
		if !ruled.again && ruled.off == "" {
			how = ruled.outcome
			move = func() error {
				_, err := r.store.SettleStopping(ctx, task.Identity, w.lease, task.Generation, task.Cancels, "resolve:"+standing.Run,
					ruled.outcome, ruled.result)
				return err
			}
		}
	}
	return w.moves(ctx, found, task, how, move)
}

// unconfirmed blocks the room during grace for an unconfirmed remote stop, then defers the task so subsequent tasks can proceed.
func (w *worker) unconfirmed(ctx context.Context, found room.Room, task room.Task, why string) bool {
	r := w.runtime
	if time.Since(task.Updated) < r.grace {
		w.blocked = true
		return false
	}
	return w.moves(ctx, found, task, room.Deferred, func() error {
		_, err := r.store.DeferStopping(ctx, task.Identity, w.lease, task.Generation, task.Cancels, why)
		return err
	})
}

// findRemote recovers an indeterminate remote task by re-adopting an active run, settling a finished run, or requeuing/deferring after grace.
func (w *worker) findRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	seat, standing, took, err := r.standing(ctx, found, member, task)
	if err != nil {
		r.failedAt(ctx, found.ID, member.ID, err)
	}
	switch {
	case err != nil && (link.Reauthorize(err) || missing(err)):
		took = false
	case err != nil && time.Since(cmp.Or(task.Lost, task.Updated)) < r.grace:
		w.blocked = true
		return false
	case err != nil:
		why := outOfReach(err)
		return w.moves(ctx, found, task, room.Deferred, func() error {
			_, err := r.store.Defer(ctx, task.Identity, w.lease, task.Generation, task.Cancels, why)
			return err
		})
	}
	if !took {
		if time.Since(cmp.Or(task.Lost, task.Updated)) < r.grace {
			w.blocked = true
			return false
		}
		return w.moves(ctx, found, task, room.Queued, func() error {
			_, err := r.store.Requeue(ctx, task.Identity, w.binding, task.Generation, task.Cancels)
			return err
		})
	}
	if !standing.Over() {
		try, err := r.store.Adopt(ctx, task.Identity, w.lease, task.Generation, task.Cancels)
		if err != nil {
			if !w.fenced(err) && !moved(err) {
				r.troubled(ctx, err, "Failed to re-adopt remote reply run")
				w.blocked = true
			}
			return false
		}
		task.Status = room.Running
		a := &attempt{runtime: r, found: found, member: member, settings: r.config, task: task, try: try,
			origin: room.Origin(task.Identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
			done: make(chan struct{}), remote: true}
		r.enter(a)
		defer r.forget(a)
		log.Info().Str("room", found.ID).Str("member", member.ID).Str("task", task.Task).Str("run", standing.Run).
			Msg("Resumed tracking remote reply")
		w.trace(ctx, a, seat, standing.Run)
		return true
	}
	ruled, err := r.judgeRemote(ctx, found, member, task, standing, seat)
	if err != nil {
		w.blocked = true
		return false
	}
	record := runner.Record{ID: standing.Run}
	how, _, move := w.ruling(ctx, task, record, ruled)
	return w.moves(ctx, found, task, how, move)
}

// strayRemote resolves an unfollowed remote task marked running under this lease by tracing, settling, requeuing, or deferring after grace.
func (w *worker) strayRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	try := room.Attempt{Identity: task.Identity, Lease: w.lease, Generation: task.Generation, Cancels: task.Cancels}
	seat, standing, took, err := r.standing(ctx, found, member, task)
	if err != nil {
		r.failedAt(ctx, found.ID, member.ID, err)
	}
	switch {
	case err != nil && (link.Reauthorize(err) || missing(err)):
		took = false
	case err != nil && time.Since(task.Updated) < r.grace:
		w.blocked = true
		return false
	case err != nil:
		why := outOfReach(err)
		return w.moves(ctx, found, task, room.Deferred, func() error {
			_, err := r.store.DeferRunning(ctx, try, why)
			return err
		})
	}
	if !took {
		return w.moves(ctx, found, task, room.Queued, func() error {
			_, err := r.store.RequeueRunning(ctx, try)
			return err
		})
	}
	a := &attempt{runtime: r, found: found, member: member, settings: r.config, task: task, try: try,
		origin: room.Origin(task.Identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{}), remote: true}
	r.enter(a)
	defer r.forget(a)
	if standing.Over() {
		w.settleRemote(ctx, a, standing, seat)
		return true
	}
	w.trace(ctx, a, seat, standing.Run)
	return true
}
