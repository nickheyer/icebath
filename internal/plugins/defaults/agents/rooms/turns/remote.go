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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a reply of a member of another icebath is followed: its status read every so often, the wait doubled each time it did not change
// up to the most, and the dispatch sent again under its key this often while it is not known whether it was taken
const (
	pollLeast   = 250 * time.Millisecond
	pollMost    = 2 * time.Second
	resendEvery = 5 * time.Second
)

// Why a reply of a member of another icebath waits for the user, as its deferral records it. Each stands where the other icebath
// writes member_unavailable: a run there that can't be looked at for as long as a lost reply waits for a record of its run is put off,
// and so is a stop of it that is not confirmed in that time
const (
	// The icebath of the member could not be reached
	unreachableWhy = "member_unreachable"
	// The icebath of the member no longer takes the seat as it was given, and seating it again failed
	unseatedWhy = "member_unseated"
	// The icebath of the member answers, but its run did not stop
	unconfirmedWhy = "member_unavailable"
)

// How this icebath sends the grant revokes it owes: at most this many at one look at the rooms, all at once, each given this long, and
// a revoke that failed sent again after a wait that starts at the first and doubles with each failure up to the most. The seats of a
// room taken back as the room goes are sent this many at the same time too, each given as long
const (
	revokesPerLook = 8
	revokeWait     = 3 * time.Second
	revokeFirst    = 5 * time.Second
	revokeMost     = time.Hour
)

// unseated is the failure to seat a member of another icebath again, with what went wrong at each peer that was asked
type unseated struct {
	failures []error
}

// Error gives what went wrong at each peer, one after another
func (u *unseated) Error() string {
	words := make([]string, len(u.failures))
	for i, failure := range u.failures {
		words[i] = failure.Error()
	}
	return strings.Join(words, " ")
}

// away reports whether no peer that was asked could be reached, so seating the member again waits for its icebath to answer
func (u *unseated) away() bool {
	for _, failure := range u.failures {
		if !unreachable(failure) {
			return false
		}
	}
	return len(u.failures) > 0
}

// outOfReach returns the word that a reply waits for when the run of its member of another icebath can't be looked at for the error
// given: the member could not be seated again, or its icebath could not be reached
func outOfReach(err error) string {
	if refused, ok := errors.AsType[*unseated](err); ok && !refused.away() {
		return unseatedWhy
	}
	return unreachableWhy
}

// missing reports whether the icebath of the member answered that it has no such run, such as one it removed past its time
func missing(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && failure.Status == http.StatusNotFound
}

// Seats the member of another icebath in the room again: the peer whose address is the member's, of the profile that seated it first,
// otherwise of any profile of this computer, is asked for a new grant of the seat for the room as it is hosted now. The link as kept.
// A seat that no peer gave comes back as unseated
func (r *Runtime) relink(ctx context.Context, found room.Room, member room.Member) (room.Link, error) {
	if r.peers == nil || member.Peer == nil {
		return room.Link{}, &unseated{failures: []error{errors.New("None of this icebath's peers can reach the member, so it can't be " +
			"seated.")}}
	}
	address, _, _ := strings.Cut(member.Peer.URL, "/p/")
	if address == "" {
		return room.Link{}, &unseated{failures: []error{fmt.Errorf("Where %s answers from is not known here. Seat it again: add its "+
			"icebath as a peer, then make the room again with it.", member.Answers())}}
	}
	located := r.peers.Find(address)
	// The profile that seated the member and the peer it seated it through go first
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
			// That icebath granted a seat the room never uses, so the grant is revoked with the room's
			if invited.Catalog.URL != "" {
				r.forgo(ctx, found.ID, member.ID, invited.Catalog.URL, invited.Grant)
			}
			failures = append(failures, fmt.Errorf("The peer %s is another icebath than the one %s answers from.", target, member.Answers()))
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
		log.Info().Str("room", found.ID).Str("member", member.ID).Str("peer", target.String()).Msg("A member of another icebath was seated again")
		return kept, nil
	}
	if len(failures) == 0 {
		failures = append(failures, fmt.Errorf("No local profile has a peer at %s, where %s answers from. Add it as a peer with its key, "+
			"and the member is seated again.", address, member.Answers()))
	}
	return room.Link{}, &unseated{failures: failures}
}

// Environment the requests to the icebath of a member are made in: that of the profile that seated it, otherwise of the profile in use
func (r *Runtime) env(member room.Member) *config.Config {
	if member.Peer != nil && member.Peer.Via != "" && r.config.Exists(member.Peer.Via) {
		return r.config.In(member.Peer.Via)
	}
	return r.config
}

// The seat of the member of another icebath as the room reaches it now, with the catalog it was seated under: seated again where it has
// no link or its link has to be seated again, and its grant renewed before its time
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
		r.mark(ctx, found.ID, member.ID, room.LinkReauthorize, "The profile's permissions there changed.")
		return link.Seat{}, link.Catalog{}, errors.New("The member's permissions changed at its icebath, so it is seated again.")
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

// Forgo makes sure a grant handed for the seat of the member, and never kept as its link, is revoked at the address of the member: held
// while the room lives, so the seat the room uses stays and the end of the room revokes it, and owed at once for a room that was
// disbanded or is gone, sent by the look at the rooms until it lands or the grant expires. A revoke that can't be owed, as too many are
// owed already, is sent at once, and an error tells when that failed too, as it does when the room has too many grants held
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
		return fmt.Errorf("The grant of the member %s of the room %s could not be kept to be revoked later, as too many grant revokes are "+
			"owed, and revoking it now failed: %s", member, id, strs.Full(failed.Error()))
	}
	return nil
}

// revokeLanded reports whether a revoke sent to the icebath of a member is done with: that icebath took it, or refused the grant as one
// it can't verify or a seat it no longer holds, which proves the grant passes there no more. Every other failure, a refusal for a change
// of what the profile may do among them, leaves the grant to be revoked again
func revokeLanded(err error) bool {
	if err == nil {
		return true
	}
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && (failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden) &&
		(failure.Code == link.CodeGrant || failure.Code == link.CodeReauthorize)
}

// revokeDelay is how long an owed revoke waits to be sent again after the send that failed, given the sends that failed before it: the
// first wait, doubled with each of them, never longer than the most
func revokeDelay(attempts int) time.Duration {
	return min(revokeMost, revokeFirst<<min(max(attempts, 0), 20))
}

// forgo is Forgo with what failed told in the log, for a grant the caller can do no more about
func (r *Runtime) forgo(ctx context.Context, id, member, address, grant string) {
	if err := r.Forgo(ctx, id, member, address, grant); err != nil {
		r.troubled(ctx, err, "A grant handed for the seat of a remote member could not be kept to be revoked")
	}
}

// Revoking has the look at the rooms send the grant revokes this icebath owes now, rather than at the next poll
func (r *Runtime) Revoking() {
	r.signal()
}

// revokeOwed sends the grant revokes this icebath owes that are due, a few at once, each to the address of the member whose grant it
// revokes. A revoke the member icebath took, or that it answered by refusing the grant as one it can't verify or a seat it no longer
// holds, is forgotten. One that failed is sent again after a wait that doubles with each failure, until its grant expires. A full set of
// due revokes has the next look come at once. The grants themselves are never written to the log
func (r *Runtime) revokeOwed(ctx context.Context) {
	if r.stopping() {
		return
	}
	due, err := r.store.DueRevokes(ctx, revokesPerLook)
	if err != nil {
		r.troubled(ctx, err, "The grant revokes owed to members of other icebaths could not be read")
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

// revoke sends one owed or held revoke and settles it by what came of it, and reports whether it landed and was forgotten. A send cut
// short as icebath stops leaves the revoke as it was. One that failed keeps its place, held or owed, with the failure counted and a
// later time to be sent again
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
			Time("retry", retry).Err(err).Msg("A grant revoke owed to a remote member's icebath is not sent yet")
	}
	if err := r.store.SettleRevoke(ctx, owed.Room, owed.Member, owed.Digest, retry); err != nil {
		r.troubled(ctx, err, "A grant revoke owed to a remote member's icebath could not be settled")
		return false
	}
	return landed
}

// revokeEach runs send for each of the n revokes by its place, at most revokesPerLook of them at the same time, and returns how many of
// them did not land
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

// Retained sends every revoke held for the room right away, revokesPerLook at a time and each within revokeWait, to the address of the
// member whose grant it revokes, and returns how many did not land. A held revoke is a grant handed for a seat of the room that the
// room does not use, kept until the room goes while the grant still serves. One that landed is forgotten. One that failed stays held
// with the failure counted, and is due as soon as the links of the room are retired with their grants owed, so the look at the rooms
// sends it again until it lands or its grant expires. The error tells that the held revokes could not be read
func (r *Runtime) Retained(ctx context.Context, id string) (int, error) {
	held, err := r.store.HeldRevokes(ctx, id)
	if err != nil {
		return 0, err
	}
	return revokeEach(len(held), func(i int) bool {
		return r.revoke(ctx, held[i])
	}), nil
}

// Recall takes back the seats a room gave its members of other icebaths, once this icebath gave the room up to another icebath: every
// revoke held for the room and the grant of every link the room keeps are sent to the icebaths of their members right away,
// revokesPerLook at a time and each within revokeWait, a link's grant in the environment of the profile that seated its member. When
// every one of them landed, the links are deleted. Otherwise the links are dropped with the grant of each owed, and the held revokes
// left made due, which the look at the rooms is asked to send at once and sends again until each lands or its grant expires. The links
// go in a write that icebath stopping does not cut short, so no grant they hold is dropped without its revoke landed or owed. A room
// this icebath hosts keeps its seats, and Recall refuses it
func (r *Runtime) Recall(ctx context.Context, id string) error {
	authority, err := r.store.Authority(ctx)
	if err != nil {
		return err
	}
	members := map[string]room.Member{}
	found, err := r.store.Room(ctx, id, true)
	switch {
	case err == nil && found.Authority == authority:
		return fmt.Errorf("The room %s is hosted by this icebath, so the seats it gave members of other icebaths stay.", id)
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
			Msg("The grant of a seat in a room given up to another icebath was not revoked, so it is owed")
		return false
	})
	settled := context.WithoutCancel(ctx)
	if missed == 0 {
		gone, err := r.store.DeleteLinks(settled, id)
		if err != nil {
			return err
		}
		if gone > 0 {
			log.Info().Str("room", id).Int("links", gone).Msg("The seats of a room given up to another icebath were taken back")
		}
		return nil
	}
	if _, err := r.store.RetireLinks(settled, id, true, nil); err != nil {
		return err
	}
	log.Info().Str("room", id).Int("unrevoked", missed).
		Msg("The seats of a room given up to another icebath are owed to be taken back, and the look at the rooms sends each again")
	r.signal()
	return nil
}

// Notes how the link to a member stands, what can't be noted told in the log
func (r *Runtime) mark(ctx context.Context, id, member, status, why string) {
	if _, err := r.store.MarkLink(ctx, id, member, status, why); err != nil {
		r.troubled(ctx, err, "How a member of another icebath is reached could not be noted")
	}
}

// Notes what a failure to reach the icebath of a member says of the link to it. A member that could not be seated again keeps what
// each peer answered on its link, which tells the user what to do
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

// Whether the failure is one of reaching the other icebath, which a later try may get past
func unreachable(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && failure.Retryable()
}

// Whether a request whose answer did not come may have been taken all the same
func ambiguous(err error) bool {
	failure, ok := errors.AsType[*peers.Failure](err)
	return ok && failure.Sent && (failure.Status == 0 || failure.Status >= 500)
}

// The dispatch of the try of the task of a member of another icebath, the files it is handed with their bytes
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
		return link.Dispatch{}, nil, fmt.Errorf("The icebath for %s does not accept files, and the reply has %s.", member.Answers(),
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

// Has the member of another icebath answer: its seat reached, the files of the reply handed over and the reply asked for under the key
// of its try, then followed there until it ended and ended here by what came of it. A reply that could not be asked for waits its turn
// again after a while, or is put off with why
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
		// The offer of the profile changed under the same policy, such as its address: the room takes it and asks again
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
	// A dispatch whose answer did not come may have been taken: it is sent again under its key, which gives the run it started, until it
	// is known, as long as the room is this worker's and no stop was asked
	for err != nil && ambiguous(err) && !w.lost && !r.stopping() {
		time.Sleep(resendEvery)
		if !w.renew(ctx) {
			break
		}
		if task, read := r.store.Task(ctx, a.task.Identity); read == nil && task.Status == room.Stopping {
			break
		}
		admitted, err = seat.Dispatch(ctx, dispatch)
	}
	if err != nil {
		r.failedAt(ctx, a.found.ID, a.member.ID, err)
		if ambiguous(err) {
			// Whether the member took it is not known: the try stays as it is, for the next holder of the room to find by its key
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
		r.troubled(ctx, err, "A remote member's reply receipt could not be saved")
	}
	if receipt.Run == "" {
		receipt.Run = admitted.Run
	}
	r.mu.Lock()
	delete(r.backoff, a.found.ID)
	r.mu.Unlock()
	log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
		Str("run", receipt.Run).Msg("A member of another icebath answers")
	w.trace(ctx, a, seat, receipt.Run)
}

// Ends a try whose reply could not be asked for: back in the queue after a wait that doubles when the other icebath could not be
// reached, also to seat the member again, or the file of the rooms was busy, and for a member to be seated again. Put off for
// unseatedWhy when seating the member again was refused, its link keeping what each peer answered. Else put off with why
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
				Msg("A remote member's reply is waiting for its icebath to be reachable")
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
		log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Err(cause).Msg("A remote member's reply could not be requested")
	}
}

// Puts off a followed try of a member of another icebath for the word given, as its run there could not be looked at for as long as a
// lost reply waits for a record of its run: the reply waits for the user, and a retry takes the run up again where it still goes on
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
			Msg("A remote member's reply was put off, as its run could not be looked at")
	}
}

// Notes the run at the icebath of the member as the one the try stands for, what was not noted told in the log
func (w *worker) receipt(ctx context.Context, a *attempt, run string) {
	r := w.runtime
	_, err := r.store.SaveReceipt(ctx, room.Receipt{Room: a.found.ID, Task: a.task.Task, Generation: a.try.Generation, Member: a.member.ID,
		Authority: a.found.Authority, Epoch: a.found.Epoch, Installation: a.member.Peer.Installation, Profile: a.member.Peer.Profile,
		Run: run})
	if err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "A remote member's reply receipt could not be saved")
	}
}

// Takes up the run of the try before this one when it still goes on at the icebath of the member, or ended there by itself with an
// outcome the room never took, as a try put off while that icebath could not be reached leaves it: this try follows that run, or ends
// by what it came to, so the member does not answer twice. The run is the one the receipt of the earlier try names, otherwise the one
// the icebath of the member took for that try, as a dispatch whose answer never came leaves no receipt. true when it did, and nothing
// more is done for this try. A run there that can't be looked at now leaves this try back in the queue, with that run noted for it when
// it is known, so the try after it looks again. A run that was stopped or cut off there, none taken, one the icebath no longer has, and a
// seat it no longer takes, so no run of it goes on, leave the try to ask for a reply of its own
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
				Msg("The run of a remote member's earlier try could not be read, so the reply is asked for again")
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
		Str("run", earlier.Run).Msg("A remote member's reply goes on in the run of its earlier try")
	if standing.Over() {
		w.settleRemote(ctx, a, standing, seat)
		return true
	}
	w.trace(ctx, a, seat, earlier.Run)
	return true
}

// Whether the run at the icebath of a member was cut off by what is no doing of the reply, such as that icebath stopping or going away
// before the run ended
func cutOff(standing link.Standing) bool {
	return standing.Halt == runner.HaltShutdown || standing.Halt == runner.HaltProfile || standing.Halt == runner.HaltSession ||
		standing.Halt == runner.HaltPaused || standing.Halt == runner.HaltCut
}

// Follows the run of the try at the icebath of its member until it ended: how it stands read every so often, a stop asked in the room
// passed on, its approvals shown in the room and answered there, and then the try ended by what came of it. A seat that icebath no
// longer takes is seated again and the run followed under the new grant. A run that can't be looked at for as long as a lost reply
// waits for a record of its run puts the try off, for unseatedWhy when seating the member again was refused and for unreachableWhy
// otherwise. A lease lost, or icebath stopping, leaves the run to whoever holds the room next, which finds it by its receipt
func (w *worker) trace(ctx context.Context, a *attempt, seat link.Seat, run string) {
	r := w.runtime
	a.elsewhere = "peer-run:" + run
	wait := pollLeast
	stopped := false
	var last link.Standing
	// When the reads of how the run stands began to fail, zero while they succeed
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
				// Seating the member again was refused, so what the run comes to can't be read and the reply waits for the user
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
			time.Sleep(wait)
			wait = min(wait*2, pollMost)
			continue
		}
		failing = time.Time{}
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
		select {
		case <-time.After(wait):
		case <-a.changed:
		}
	}
}

// Takes the approvals a run at the icebath of a member waits on to the room, and the answers given in the room back to it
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
			r.troubled(ctx, err, "The approvals a room waits on could not be read")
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
				r.troubled(ctx, err, "An approval answer could not be sent to the member's icebath")
				return
			}
		}
		if w.took(ctx, ask) {
			a.asked = ""
		}
	}
}

// What a run at the icebath of a member came to for its task: cut off by what is no doing of the reply, such as that icebath stopping or
// going away before the run ended, waits its turn again. Stopped there by other means, failed or past its time has failed. Completed is
// settled with its text and the files it shared pulled into the room for the event its reply is written under
func (r *Runtime) judgeRemote(ctx context.Context, found room.Room, member room.Member, task room.Task, standing link.Standing,
	seat link.Seat) (verdict, error) {
	cut := cutOff(standing)
	switch {
	case cut && task.Generation >= cutTries:
		return verdict{off: cutWhy}, nil
	case cut:
		return verdict{again: true}, nil
	case standing.Status == room.GuestCancelled:
		return failure(strs.Filled(standing.Error, "The reply was stopped on the member's icebath."), "", 0), nil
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
	return verdict{outcome: room.Settled, result: room.Result{Text: text, Files: shared, Truncated: truncated}}, nil
}

// The text of a reply of a member of another icebath and the files it shared, pulled from there into the room and committed to the event
// its reply is written under. A file the room can't keep is named in a note of the text that says why
func (r *Runtime) pulled(ctx context.Context, found room.Room, member room.Member, task room.Task, standing link.Standing,
	seat link.Seat) (string, []room.File, error) {
	text, notes := standing.Output, []string{}
	if len(standing.Files) == 0 {
		return text, nil, nil
	}
	var kept []string
	for i, listed := range standing.Files {
		if i >= room.MaxMessageFiles {
			notes = append(notes, fmt.Sprintf("[%s was not shared. One message shares %d files at most.]", listed.Name, room.MaxMessageFiles))
			continue
		}
		data, err := seat.Pull(ctx, listed)
		if err != nil {
			if unreachable(err) || link.Reauthorize(err) {
				return "", nil, err
			}
			notes = append(notes, "["+listed.Name+" was not shared. "+strs.Full(err.Error())+"]")
			continue
		}
		file, err := r.store.Put(ctx, room.Upload{Room: found.ID, ID: "peer." + standing.Run + "." + strconv.Itoa(i), Name: listed.Name,
			Mime: listed.Mime, Data: data})
		switch {
		case errors.Is(err, room.ErrFile):
			notes = append(notes, "["+listed.Name+" was not shared. "+err.Error()+"]")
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
			notes = append(notes, "[The reply's files were not shared. "+err.Error()+"]")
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

// Ends a followed try of a member of another icebath by what its run came to, in one move, as conclude ends one that ran here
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
			return errors.New("The reply could not be stored, so it is recorded as failed.")
		}
		return err
	})
	if landed {
		log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
			Str("run", standing.Run).Str("came", how).Msg("A remote member's reply finished")
	}
}

// How the run of a try of a member of another icebath stands there, by its receipt or, without one, by the try. false when its icebath
// took no run of the try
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

// Forgets the receipt of a try whose run the icebath of the member answered it does not hold, so the try reads as one with no run
// there, what can't be forgotten told in the log
func (r *Runtime) unnoted(ctx context.Context, receipt room.Receipt) {
	if _, err := r.store.DropReceipt(ctx, receipt); err != nil {
		r.troubled(ctx, err, "The receipt of a run a remote member's icebath no longer holds could not be dropped")
	}
}

// Asks the run of the try of a member of another icebath to stop, saying why, without waiting for it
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
			log.Debug().Str("room", found.ID).Str("member", member.ID).Err(err).Msg("A remote member's reply could not be asked to stop")
		}
	}()
}

// Finishes a stop asked of a try of a member of another icebath: its run there asked to stop and, once it ended, the try cancelled, or
// settled all the same when it ended by itself first. A run still going, or one that can't be looked at, keeps the room waiting for as
// long as a lost reply waits for a record of its run from when the stop was asked. Past that the try is put off as findRemote puts one
// off, never cancelled, as the run may still go on there: for unconfirmedWhy when its icebath answers and the run did not stop, for
// unseatedWhy when seating the member again was refused, and for unreachableWhy otherwise. Whether the try was moved
func (w *worker) stopRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	seat, standing, took, err := r.standing(ctx, found, member, task)
	if err != nil {
		r.failedAt(ctx, found.ID, member.ID, err)
		if !link.Reauthorize(err) && !missing(err) {
			return w.unconfirmed(ctx, found, task, outOfReach(err))
		}
		// The seat is no longer the room's, or the icebath of the member no longer has the run, so no run of it goes on for the room:
		// the stop is over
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
			// The files of a run that ended there can't be pulled while its icebath can't be reached. A seat it no longer takes is marked
			// to be seated again, and the next look pulls them under the new grant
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

// Keeps the room waiting while a stop of a try of a member of another icebath is not confirmed, for as long as a lost reply waits for a
// record of its run from when the stop was asked, then puts the try off for the word given, so the replies after it go on. It is never
// cancelled, as its run may still go on there. Whether the try was moved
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

// Looks for a lost try of a member of another icebath where it ran: one whose run still goes on there is taken up again and followed from
// here. One whose run ended is ended by what it came to. One its icebath took no run of, or no longer has the run of, waits its turn
// again once the grace is over, and so does one whose seat that icebath no longer takes, as no run of it goes on. One whose run can't be
// looked at keeps the room waiting for the grace, then is put off for unseatedWhy when seating the member again was refused and for
// unreachableWhy otherwise, so the replies after it go on. Whether the try was moved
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
				r.troubled(ctx, err, "A remote member's running reply could not be followed again")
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
			Msg("A remote member's running reply is followed again")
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

// Ends a try of a member of another icebath that stands as running under this very lease while no worker follows it: one whose run still
// goes on is followed from here, one that ended is ended by what it came to, one its icebath never took, no longer has the run of or
// no longer takes the seat of waits its turn again. One whose run can't be looked at keeps the room waiting for the grace, then is put
// off as findRemote puts one off. Whether the try was moved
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
