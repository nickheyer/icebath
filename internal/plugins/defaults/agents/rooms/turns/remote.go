package turns

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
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

// Why a reply of a member of another icebath waits or failed, beyond those a provider gives
const (
	// The icebath of the member could not be reached
	unreachableWhy = "member_unreachable"
	// The icebath of the member no longer takes the seat as it was given, and seating it again failed
	unseatedWhy = "member_unseated"
)

// Seats the member of another icebath in the room again: the peer whose address is the member's, of the profile that seated it first,
// else of any profile of this computer, is asked for a new grant of the seat for the room as it is hosted now. The link as kept
func (r *Runtime) relink(ctx context.Context, found room.Room, member room.Member) (room.Link, error) {
	if r.peers == nil || member.Peer == nil {
		return room.Link{}, errors.New("No peer of this icebath reaches the member, so it can't be seated.")
	}
	address, _, _ := strings.Cut(member.Peer.URL, "/p/")
	if address == "" {
		return room.Link{}, fmt.Errorf("Where %s answers from is not known here. Seat it again: add its icebath as a peer, then make the room "+
			"anew with it.", member.Answers())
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
	var failures []string
	for _, each := range located {
		target, err := r.peers.Target(r.config.In(each.Profile), each.Peer.Name+"/"+member.Peer.Profile)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		invited, err := link.Invite(ctx, target, link.Invitation{Room: found.ID, Home: spans[0].Authority, Authority: found.Authority,
			Epoch: found.Epoch, Member: member.ID})
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		if invited.Catalog.Installation != member.Peer.Installation {
			failures = append(failures, fmt.Sprintf("The peer %s is another icebath than the one %s answers from.", target, member.Answers()))
			continue
		}
		if invited.Catalog.URL == "" {
			failures = append(failures, invited.Catalog.Unreachable())
			continue
		}
		catalog, err := json.Marshal(invited.Catalog)
		if err != nil {
			return room.Link{}, err
		}
		kept := room.Link{Room: found.ID, Member: member.ID, URL: invited.Catalog.URL, Grant: invited.Grant, Catalog: string(catalog),
			Status: room.LinkReady}
		if err := r.store.SaveLink(ctx, kept); err != nil {
			return room.Link{}, err
		}
		log.Info().Str("room", found.ID).Str("member", member.ID).Str("peer", target.String()).Msg("A member of another icebath was seated again")
		return kept, nil
	}
	if len(failures) == 0 {
		return room.Link{}, fmt.Errorf("No profile of this computer has a peer at %s, where %s answers from. Add it as a peer with its key, "+
			"and the member is seated again.", address, member.Answers())
	}
	return room.Link{}, errors.New(strings.Join(failures, " "))
}

// Environment the requests to the icebath of a member are made in: that of the profile that seated it, else of the profile in use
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
		r.mark(ctx, found.ID, member.ID, room.LinkReauthorize, "What the profile may do there changed.")
		return link.Seat{}, link.Catalog{}, errors.New("What the member may do changed at its icebath, so it is seated again.")
	}
	adopted, err := json.Marshal(renewed.Catalog)
	if err != nil {
		return link.Seat{}, link.Catalog{}, err
	}
	kept.Grant, kept.Catalog, kept.URL, kept.Status, kept.Error = renewed.Grant, string(adopted), renewed.Catalog.URL, room.LinkReady, ""
	if err := r.store.SaveLink(ctx, kept); err != nil {
		return link.Seat{}, link.Catalog{}, err
	}
	seat.URL, seat.Grant = kept.URL, kept.Grant
	return seat, renewed.Catalog, nil
}

// Notes how the link to a member stands, what can't be noted told in the log
func (r *Runtime) mark(ctx context.Context, id, member, status, why string) {
	if err := r.store.MarkLink(ctx, id, member, status, why); err != nil {
		r.troubled(ctx, err, "How a member of another icebath is reached could not be noted")
	}
}

// Notes what a failure to reach the icebath of a member says of the link to it
func (r *Runtime) failedAt(ctx context.Context, id, member string, err error) {
	switch {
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
		return link.Dispatch{}, nil, fmt.Errorf("The icebath of %s takes no files, and the reply is handed %s.", member.Answers(),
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
		r.troubled(ctx, err, "The receipt of a reply of a member of another icebath could not be kept")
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
// reached or the file of the rooms was busy, and for a member seated again; else put off with why
func (w *worker) unsent(ctx context.Context, a *attempt, cause error) {
	r := w.runtime
	defer a.finish()
	if unreachable(cause) || link.Reauthorize(cause) || errors.Is(cause, room.ErrBusy) {
		w.wait(r.backOff(a.found.ID))
		if w.land(ctx, func() error {
			_, err := r.store.RequeueRunning(ctx, a.try)
			return err
		}) {
			log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Err(cause).
				Msg("A reply of a member of another icebath waits for its icebath to be reached")
		}
		return
	}
	why := strs.Fit(strs.Full(cause.Error()), maxReason, "…")
	if w.land(ctx, func() error {
		_, err := r.store.DeferRunning(ctx, a.try, why)
		return err
	}) {
		log.Warn().Str("room", a.found.ID).Str("member", a.member.ID).Err(cause).Msg("A reply of a member of another icebath could not be asked for")
	}
}

// Follows the run of the try at the icebath of its member until it ended: how it stands read every so often, a stop asked in the room
// passed on, its approvals shown in the room and answered there, and then the try ended by what came of it. A lease lost, or icebath
// stopping, leaves the run to whoever holds the room next, which finds it by its receipt
func (w *worker) trace(ctx context.Context, a *attempt, seat link.Seat, run string) {
	r := w.runtime
	a.elsewhere = "peer-run:" + run
	wait := pollLeast
	stopped := false
	var last link.Standing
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
				// The seat is no longer the room's: what the run came to can't be read, so the reply waits for the person
				w.settleRemote(ctx, a, link.Standing{Run: run, Status: room.GuestFailed, Error: "The icebath of the member no longer takes " +
					"the seat, so how its reply ended can't be read."}, seat)
				return
			}
			time.Sleep(wait)
			wait = min(wait*2, pollMost)
			continue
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
				r.troubled(ctx, err, "An answer to an approval could not be taken to the icebath of the member")
				return
			}
		}
		if w.took(ctx, ask) {
			a.asked = ""
		}
	}
}

// What a run at the icebath of a member came to for its task: cut off by what is no doing of the reply, such as that icebath stopping or
// going away before the run ended, waits its turn again; stopped there by other means, failed or past its time has failed; completed is settled with its text and the
// files it shared pulled into the room for the event its reply is written under
func (r *Runtime) judgeRemote(ctx context.Context, found room.Room, member room.Member, task room.Task, standing link.Standing,
	seat link.Seat) (verdict, error) {
	cut := standing.Halt == runner.HaltShutdown || standing.Halt == runner.HaltProfile || standing.Halt == runner.HaltSession ||
		standing.Halt == runner.HaltPaused || standing.Halt == runner.HaltCut
	switch {
	case cut && task.Generation >= cutTries:
		return verdict{off: cutWhy}, nil
	case cut:
		return verdict{again: true}, nil
	case standing.Status == room.GuestCancelled:
		return failure(strs.Filled(standing.Error, "The reply was stopped at the icebath of the member."), "", 0), nil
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
// its reply is written under; a file the room can't keep is named in a note of the text that says why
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
			notes = append(notes, "[The files of the reply were not shared. "+err.Error()+"]")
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
			return errors.New("The reply could not be kept as it came, so it is kept as failed.")
		}
		return err
	})
	if landed {
		log.Info().Str("room", a.found.ID).Str("member", a.member.ID).Str("task", a.task.Task).Int64("try", a.try.Generation).
			Str("run", standing.Run).Str("came", how).Msg("A reply of a member of another icebath ended")
	}
}

// How the run of a try of a member of another icebath stands there, by its receipt or, without one, by the try; false when its icebath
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
			log.Debug().Str("room", found.ID).Str("member", member.ID).Err(err).Msg("A reply of a member of another icebath could not be asked to stop")
		}
	}()
}

// Finishes a stop asked of a try of a member of another icebath: its run there asked to stop and, once it ended, the try cancelled, or
// settled all the same when it ended by itself first. A run still going leaves the room blocked; whether the try was moved
func (w *worker) stopRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	seat, standing, took, err := r.standing(ctx, found, member, task)
	if err != nil {
		r.failedAt(ctx, found.ID, member.ID, err)
		if !link.Reauthorize(err) {
			w.blocked = true
			return false
		}
		// The seat is no longer the room's, so no run of it goes on for the room: the stop is over
		took = false
	}
	if took && !standing.Over() {
		if _, err := seat.Stop(ctx, standing.Run, stopWhy); err != nil {
			r.failedAt(ctx, found.ID, member.ID, err)
		}
		w.blocked = true
		return false
	}
	how := room.Cancelled
	move := func() error {
		_, err := r.store.CompleteStop(ctx, task.Identity, task.Cancel, task.Cancels)
		return err
	}
	if took && standing.Status != room.GuestCancelled {
		ruled, err := r.judgeRemote(ctx, found, member, task, standing, seat)
		if err != nil {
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

// Looks for a lost try of a member of another icebath where it ran: one whose run still goes on there is taken up again and followed from
// here; one whose run ended is ended by what it came to; one its icebath took no run of waits its turn again once the grace is over.
// Whether the try was moved
func (w *worker) findRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	seat, standing, took, err := r.standing(ctx, found, member, task)
	switch {
	case err != nil && link.Reauthorize(err):
		took = false
	case err != nil:
		r.failedAt(ctx, found.ID, member.ID, err)
		w.blocked = true
		return false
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
				r.troubled(ctx, err, "A reply of a member of another icebath that goes on there could not be taken up again")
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
			Msg("A reply of a member of another icebath that goes on there is followed again")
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
// goes on is followed from here, one that ended is ended by what it came to, one its icebath never took waits its turn again. Whether the
// try was moved
func (w *worker) strayRemote(ctx context.Context, found room.Room, member room.Member, task room.Task) bool {
	r := w.runtime
	try := room.Attempt{Identity: task.Identity, Lease: w.lease, Generation: task.Generation, Cancels: task.Cancels}
	seat, standing, took, err := r.standing(ctx, found, member, task)
	if err != nil {
		r.failedAt(ctx, found.ID, member.ID, err)
		w.blocked = true
		return false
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

// Revokes the grants the members of other icebaths of the room hold, as the room is disbanded or a member is no longer seated: nothing
// of the room is asked of them from then on. Failures are told in the log, a grant that could not be revoked running out by itself
func (r *Runtime) Unseat(ctx context.Context, found room.Room) {
	for _, member := range found.Members {
		if !member.Remote() {
			continue
		}
		kept, ok, err := r.store.Link(ctx, found.ID, member.ID)
		if err != nil || !ok {
			continue
		}
		seat := link.Seat{URL: kept.URL, Grant: kept.Grant, Env: r.env(member).Getenv}
		if err := seat.Revoke(ctx); err != nil {
			log.Info().Str("room", found.ID).Str("member", member.ID).Err(err).
				Msg("The grant of a member of another icebath could not be revoked, so it runs out by itself")
		}
	}
}
