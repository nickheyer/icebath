package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Peer sync parameters for locally hosted shared rooms.
const (
	// Interval between sync rounds across all share targets.
	syncEvery = time.Second
	// Timeout per HTTP sync exchange with a peer.
	syncWait = 60 * time.Second
	// Maximum events sent per room per sync round.
	syncEvents = 100
	// Maximum file chunk and queued upload bytes per sync round.
	syncFileBytes   = 3_000_000
	syncUploadBytes = room.MaxMessageBytes
	// Maximum consecutive sync rounds per peer while more data remains.
	syncRounds = 64
	// Maximum response size in bytes accepted from a peer sync endpoint.
	syncAnswer = 64 << 20
)

// target identifies a share destination by local profile and peer name.
type target struct {
	profile, peer string
}

// ack records the host response to a queued replica operation for delivery on the next sync.
type ack struct {
	Op    string `json:"op"`
	Room  string `json:"room"`
	Error string `json:"error,omitempty"`
}

// sending tracks an active chunked file transfer to a peer.
type sending struct {
	room, event string
	file        room.File
	digest      string
	data        []byte
	offset      int
}

// Pump periodically syncs locally hosted rooms with share peers, delivering events, status, evidence, file chunks, and operation acks while ingesting queued replica changes.
type Pump struct {
	verbs *Verbs
	wake  chan struct{}
	// Active peer sync goroutines awaited during shutdown.
	group sync.WaitGroup

	mu sync.Mutex
	// Active targets, pending acks, and in-flight file transfers.
	syncing map[target]bool
	acks    map[target][]ack
	sending map[target][]*sending
	// Staged work evidence records per target and room to send on the next exchange.
	staged map[target]map[string]room.Evidence
}

// Sources returns nil because Pump runs no agent turns directly.
func (p *Pump) Sources() []runner.Source {
	return nil
}

// Service registers the background room sync service.
func (p *Pump) Service() runner.Service {
	return runner.Service{Name: "rooms.sync", Title: "Shared rooms", About: "Syncs locally hosted rooms with their share peers",
		Limit: syncWait + time.Second}
}

// Start runs periodic and wake-triggered sync rounds until ctx cancels, waiting for active syncs to exit.
func (p *Pump) Start(ctx context.Context, _ *runner.Runner) error {
	defer p.group.Wait()
	for {
		p.round(ctx)
		timer := time.NewTimer(syncEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-p.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Wake triggers an immediate sync round.
func (p *Pump) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// round starts concurrent syncs for all share targets that are not currently syncing.
func (p *Pump) round(ctx context.Context) {
	shares, err := p.verbs.store.Shares(ctx, "")
	if err != nil {
		if !errors.Is(err, room.ErrClosed) {
			log.Warn().Err(err).Msg("Failed to list shared rooms for sync")
		}
		return
	}
	for _, share := range shares {
		t := target{profile: share.Profile, peer: share.Peer}
		p.mu.Lock()
		busy := p.syncing[t]
		p.syncing[t] = true
		p.mu.Unlock()
		if busy {
			continue
		}
		p.group.Go(func() {
			defer func() {
				p.mu.Lock()
				delete(p.syncing, t)
				p.mu.Unlock()
			}()
			p.sync(ctx, t)
		})
	}
}

// sync exchanges data with one peer until caught up, recording failures on affected shares.
func (p *Pump) sync(ctx context.Context, t target) {
	for range syncRounds {
		more, err := p.once(ctx, t)
		if err != nil {
			if ctx.Err() == nil {
				log.Debug().Str("peer", t.peer).Str("profile", t.profile).Err(err).Msg("Shared room sync with peer failed")
				if marked := p.verbs.store.Unsynced(ctx, t.profile, t.peer, strs.Full(err.Error())); marked != nil {
					log.Warn().Err(marked).Msg("Failed to record sync error on room shares")
				}
			}
			return
		}
		if !more {
			return
		}
	}
}

// pushedRoom is one room snapshot and event batch sent to a peer.
type pushedRoom struct {
	Room      string        `json:"room"`
	Name      string        `json:"name"`
	Members   []room.Member `json:"members"`
	Authority string        `json:"authority"`
	Epoch     int64         `json:"epoch"`
	Latest    int64         `json:"latest"`
	Events    []pushedEvent `json:"events"`
	// Serialized Told status; omitted for disbanded rooms.
	Status json.RawMessage `json:"status,omitempty"`
	// Staged work evidence for the peer replica, if ready.
	Work *room.Evidence `json:"work,omitempty"`
	// Disband timestamp in Unix milliseconds, or 0 while live.
	Disbanded int64 `json:"disbanded"`
}

// pushedEvent is a serialized room log event sent to a peer.
type pushedEvent struct {
	Seq     int64           `json:"seq"`
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Actor   room.Actor      `json:"actor"`
	Epoch   int64           `json:"epoch"`
	Payload json.RawMessage `json:"payload"`
	At      int64           `json:"at"`
}

// pushedFile is one chunk of a requested room file.
type pushedFile struct {
	Room   string    `json:"room"`
	Event  string    `json:"event"`
	File   room.File `json:"file"`
	SHA256 string    `json:"sha256"`
	Offset int64     `json:"offset"`
	Data   string    `json:"data"`
}

// syncBody is the request payload sent from a host to a peer sync endpoint.
type syncBody struct {
	// Source installation authority, display label, and public base URL.
	Home    string       `json:"home"`
	Label   string       `json:"label"`
	URL     string       `json:"url"`
	Rooms   []pushedRoom `json:"rooms"`
	Removed []string     `json:"removed"`
	Acks    []ack        `json:"acks"`
	Files   []pushedFile `json:"files"`
}

// syncResult summarizes how a peer processed a single pushed room.
type syncResult struct {
	Room      string `json:"room"`
	Stored    int64  `json:"stored"`
	Error     string `json:"error,omitempty"`
	Authority string `json:"authority,omitempty"`
	Epoch     int64  `json:"epoch,omitempty"`
	// Replica creation timestamp in Unix milliseconds, used to detect replica recreation.
	Copy int64 `json:"copy,omitempty"`
	// Work evidence acknowledgment or error/delivery status.
	Work       *workAck `json:"work,omitempty"`
	WorkError  string   `json:"work_error,omitempty"`
	WorkStatus string   `json:"work_status,omitempty"`
}

// workAck identifies an ingested work evidence record without granting authority.
type workAck struct {
	Room      string `json:"room"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	Revision  int64  `json:"revision"`
	Digest    string `json:"digest"`
	Lineage   string `json:"lineage"`
}

// ackOf constructs a workAck matching evidence.
func ackOf(evidence room.Evidence) workAck {
	return workAck{Room: evidence.Room, Authority: evidence.Authority, Epoch: evidence.Epoch, Revision: evidence.Revision,
		Digest: evidence.Digest, Lineage: evidence.Lineage}
}

// copyRoute returns the peer delivery route identifier for a replica created at made.
func copyRoute(made int64) string {
	return "copy-" + strconv.FormatInt(made, 10)
}

// queuedOp is a replica mutation queued by a peer for host execution.
type queuedOp struct {
	ID      string          `json:"id"`
	Room    string          `json:"room"`
	Op      string          `json:"op"`
	Params  json.RawMessage `json:"params"`
	Uploads []queuedUpload  `json:"uploads,omitempty"`
}

// queuedUpload stores base64-encoded file bytes for a queued peer message.
type queuedUpload struct {
	File   room.File `json:"file"`
	Upload string    `json:"upload"`
	Data   string    `json:"data"`
}

// syncAnswerBody is the response payload returned by a peer sync endpoint.
type syncAnswerBody struct {
	Installation string       `json:"installation"`
	Rooms        []syncResult `json:"rooms"`
	Removed      []string     `json:"removed"`
	Outbox       []queuedOp   `json:"outbox"`
}

// label returns this host's display label for peers (<hostname> or <hostname>/<profile>).
func label(profile string) string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		name = "icebath"
	}
	if profile != "" && profile != "default" {
		name += "/" + profile
	}
	return name
}

// once performs one sync exchange with target t and returns whether more data remains to send.
func (p *Pump) once(ctx context.Context, t target) (bool, error) {
	v := p.verbs
	cfg := v.config.In(t.profile)
	reach, err := v.peers.Target(cfg, t.peer)
	if err != nil {
		return false, err
	}
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return false, err
	}
	shares, err := v.store.SharesWith(ctx, t.profile, t.peer)
	if err != nil {
		return false, err
	}
	body := syncBody{Home: authority, Label: label(t.profile), URL: strings.TrimRight(strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)),
		"/"), Rooms: []pushedRoom{}, Removed: []string{}}
	more := false
	latest, disbanded, sent := map[string]int64{}, map[string]bool{}, map[string]room.Evidence{}
	// Restore unsent staged evidence if the RPC fails before delivery.
	p.mu.Lock()
	staged := p.staged[t]
	delete(p.staged, t)
	p.mu.Unlock()
	carried := false
	defer func() {
		if !carried {
			p.mu.Lock()
			p.restore(t, staged)
			p.mu.Unlock()
		}
	}()
	for _, share := range shares {
		found, err := v.store.Room(ctx, share.Room, true)
		switch {
		case share.Removing || errors.Is(err, room.ErrNoRoom):
			body.Removed = append(body.Removed, share.Room)
			continue
		case err != nil:
			return false, err
		case found.Authority != authority:
			continue
		}
		after := share.Pushed
		if after > found.Latest {
			after = 0
		}
		page, err := v.store.Events(ctx, found.ID, after, syncEvents, true)
		if err != nil {
			return false, err
		}
		pushed := pushedRoom{Room: found.ID, Name: found.Name, Members: found.Members, Authority: found.Authority, Epoch: found.Epoch,
			Latest: page.Latest, Events: []pushedEvent{}}
		for _, event := range page.Events {
			payload, err := json.Marshal(event.Payload)
			if err != nil {
				return false, err
			}
			pushed.Events = append(pushed.Events, pushedEvent{Seq: event.Seq, ID: event.ID, Kind: event.Kind(), Actor: event.Actor,
				Epoch: event.Epoch, Payload: payload, At: event.At.UnixMilli()})
		}
		if found.Live() {
			state, err := v.State(ctx, From{Profile: t.profile}, found.ID, false)
			if err != nil {
				return false, err
			}
			told, err := json.Marshal(Told{Standing: state.Standing, Tasks: state.Tasks, Asks: state.Asks, Stall: state.Stall,
				Pause: state.Pause})
			if err != nil {
				return false, err
			}
			pushed.Status = told
		} else {
			pushed.Disbanded, disbanded[found.ID] = found.Disbanded.UnixMilli(), true
		}
		// Include staged evidence only while the room authority and epoch still match.
		if record, ok := staged[found.ID]; ok && record.Authority == found.Authority && record.Epoch == found.Epoch {
			pushed.Work, sent[found.ID] = &record, record
		}
		latest[found.ID] = page.Latest
		more = more || page.More
		body.Rooms = append(body.Rooms, pushed)
	}
	p.mu.Lock()
	body.Acks = p.acks[t]
	p.acks[t] = nil
	budget := syncFileBytes
	var pieces []*sending
	var moved []int
	for _, file := range p.sending[t] {
		if budget <= 0 {
			break
		}
		end := min(len(file.data), file.offset+budget)
		body.Files = append(body.Files, pushedFile{Room: file.room, Event: file.event, File: file.file, SHA256: file.digest,
			Offset: int64(file.offset), Data: base64.StdEncoding.EncodeToString(file.data[file.offset:end])})
		pieces, moved = append(pieces, file), append(moved, end-file.offset)
		budget -= end - file.offset
	}
	p.mu.Unlock()
	var answer syncAnswerBody
	if err := reach.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/v1/rooms/sync", Body: body, Timeout: syncWait,
		Limit: syncAnswer}, &answer); err != nil {
		p.mu.Lock()
		p.acks[t] = append(body.Acks, p.acks[t]...)
		p.mu.Unlock()
		return false, err
	}
	carried = true
	p.mu.Lock()
	for i, file := range pieces {
		file.offset += moved[i]
	}
	kept := p.sending[t][:0]
	for _, file := range p.sending[t] {
		if file.offset < len(file.data) {
			kept = append(kept, file)
		}
	}
	p.sending[t] = kept
	more = more || len(kept) > 0
	p.mu.Unlock()
	for _, result := range answer.Rooms {
		if err := p.settle(ctx, t, result, latest[result.Room], disbanded[result.Room]); err != nil {
			return false, err
		}
		more = p.deliver(ctx, t, answer.Installation, result, sent) || more
	}
	for _, id := range answer.Removed {
		if err := v.store.Unshared(ctx, id, t.profile, t.peer); err != nil {
			return false, err
		}
	}
	var owed []ack
	for _, op := range answer.Outbox {
		answered := ack{Op: op.ID, Room: op.Room}
		if err := p.apply(ctx, t, answer.Installation, reach.String(), op); err != nil {
			answered.Error = strs.Full(worded(err))
		}
		owed = append(owed, answered)
	}
	if len(owed) > 0 {
		p.mu.Lock()
		p.acks[t] = append(p.acks[t], owed...)
		p.mu.Unlock()
		more = true
	}
	return more, nil
}

// settle applies a peer's sync result: demoting if the peer took over at a higher epoch, unsharing disbanded rooms once caught up, or updating sync progress.
func (p *Pump) settle(ctx context.Context, t target, result syncResult, latest int64, disbanded bool) error {
	v := p.verbs
	if result.Authority != "" {
		demoted, err := v.store.Demote(ctx, result.Room, result.Authority, result.Epoch)
		if err != nil {
			log.Warn().Str("room", result.Room).Str("peer", t.peer).Err(err).
				Msg("Peer hosts shared room at newer epoch, but demotion failed")
			return v.store.Synced(ctx, result.Room, t.profile, t.peer, result.Stored, strs.Full(err.Error()))
		}
		log.Info().Str("room", demoted.ID).Str("authority", demoted.Authority).Int64("epoch", demoted.Epoch).
			Msg("Shared room taken over by peer; demoting local host")
		// Recall remote seats before the replica replaces the local room.
		if err := v.runtime.Recall(ctx, demoted.ID); err != nil {
			log.Warn().Str("room", demoted.ID).Str("authority", demoted.Authority).Err(err).
				Msg("Failed to revoke remote seats after room demotion")
		}
		v.runtime.Wake()
		return nil
	}
	if result.Error == "" && disbanded && result.Stored >= latest {
		return v.store.Unshared(ctx, result.Room, t.profile, t.peer)
	}
	return v.store.Synced(ctx, result.Room, t.profile, t.peer, result.Stored, result.Error)
}

// deliver records delivery status for previously sent work evidence and stages the next evidence record for the peer.
// Returns true if a record is staged for the next exchange.
func (p *Pump) deliver(ctx context.Context, t target, installation string, result syncResult, sent map[string]room.Evidence) bool {
	v := p.verbs
	if installation == "" || result.Authority != "" || result.Copy == 0 {
		return false
	}
	route := copyRoute(result.Copy)
	if record, ok := sent[result.Room]; ok {
		status := result.WorkStatus
		switch {
		case status != "":
		case result.Work != nil && *result.Work == ackOf(record):
			status = room.SendAcked
		case result.Work != nil:
			status = room.SendInvalidAck
		}
		if status != "" {
			if _, err := v.store.SendStatus(ctx, result.Room, installation, route, record, status); err != nil && ctx.Err() == nil {
				log.Warn().Str("room", result.Room).Str("peer", t.peer).Err(err).Msg("Failed to record work evidence delivery status")
			}
		}
	}
	record, ready, err := v.store.Stage(ctx, result.Room, installation, route, result.Stored)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, room.ErrClosed) {
			log.Debug().Str("room", result.Room).Str("peer", t.peer).Err(err).Msg("Failed to stage room work evidence for peer")
		}
		return false
	}
	if !ready {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stagedFor(t)[result.Room] = record
	return true
}

// stagedFor returns the staged evidence map for target t, initializing it if needed. Caller must hold p.mu.
func (p *Pump) stagedFor(t target) map[string]room.Evidence {
	if p.staged == nil {
		p.staged = map[target]map[string]room.Evidence{}
	}
	if p.staged[t] == nil {
		p.staged[t] = map[string]room.Evidence{}
	}
	return p.staged[t]
}

// restore puts back staged evidence after a failed sync unless newer evidence was staged meanwhile. Caller must hold p.mu.
func (p *Pump) restore(t target, staged map[string]room.Evidence) {
	if len(staged) == 0 {
		return
	}
	kept := p.stagedFor(t)
	for id, record := range staged {
		if _, newer := kept[id]; !newer {
			kept[id] = record
		}
	}
}

// apply executes one queued replica operation on behalf of a peer user.
func (p *Pump) apply(ctx context.Context, t target, installation, called string, op queuedOp) error {
	v := p.verbs
	shares, err := v.store.SharesWith(ctx, t.profile, t.peer)
	if err != nil {
		return err
	}
	shared := false
	for _, share := range shares {
		shared = shared || share.Room == op.Room && !share.Removing
	}
	if !shared {
		return refuse(room.ErrNoShare, "This room is no longer shared with you.")
	}
	var change queuedChange
	if op.Op != room.OpSend {
		if err := json.Unmarshal(op.Params, &change); err != nil {
			return refuse(room.ErrInvalid, "Invalid room operation payload.")
		}
	}
	from := From{Profile: t.profile}
	switch op.Op {
	case room.OpSend:
		return p.sendFrom(ctx, installation, called, op)
	case room.OpRename:
		_, _, _, err = v.Rename(ctx, from, op.Room, change.Name, change.Event)
	case room.OpStop:
		_, _, _, err = v.Stop(ctx, from, op.Room, change.Cancel)
	case room.OpContinue:
		_, err = v.Continue(ctx, from, op.Room, change.Discussion)
	case room.OpApprove:
		_, err = v.Approve(ctx, from, op.Room, change.Member, change.Task, change.Generation, change.Request, change.Choice)
	case room.OpRetry:
		_, err = v.Retry(ctx, from, op.Room, change.Task, change.Generation, change.Cancels)
	case room.OpDiscard:
		_, err = v.Discard(ctx, from, op.Room, change.Task, change.Generation, change.Cancels)
	case room.OpDisband:
		_, _, err = v.Disband(ctx, from, op.Room)
	case room.OpConfigure:
		_, _, _, err = v.Configure(ctx, from, op.Room, change.Event, change.Purpose, change.Notes, change.Routing, change.Lead)
	case room.OpMembers:
		_, _, err = v.EditMembers(ctx, from, op.Room, change.Event, change.Revision, change.Members)
	case room.OpFetch:
		file, data, err := v.store.Fetch(ctx, op.Room, change.File, "")
		if err != nil {
			return err
		}
		_, event, err := v.store.File(ctx, op.Room, change.File, "")
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		p.mu.Lock()
		p.sending[t] = append(p.sending[t], &sending{room: op.Room, event: event, file: file, digest: hex.EncodeToString(sum[:]),
			data: data})
		p.mu.Unlock()
		return nil
	default:
		return refuse(room.ErrInvalid, "Unsupported room operation: %s.", op.Op)
	}
	return err
}

// sendFrom validates and appends a queued peer message along with its uploaded files.
func (p *Pump) sendFrom(ctx context.Context, installation, called string, op queuedOp) error {
	v := p.verbs
	var said queuedSend
	if err := json.Unmarshal(op.Params, &said); err != nil {
		return refuse(room.ErrInvalid, "Invalid message payload.")
	}
	found, err := v.own(ctx, op.Room, false)
	if err != nil {
		return err
	}
	renamed := map[string]room.File{}
	for _, upload := range op.Uploads {
		data, err := base64.StdEncoding.DecodeString(upload.Data)
		if err != nil {
			return refuse(room.ErrFile, "A message attachment arrived corrupted.")
		}
		kept, err := v.store.Put(ctx, room.Upload{Room: found.ID, ID: "peer-" + upload.Upload, Name: upload.File.Name, Mime: upload.File.Mime,
			Data: data})
		if err != nil {
			return err
		}
		renamed[upload.File.ID] = kept
	}
	files := make([]room.File, 0, len(said.Files))
	for _, listed := range said.Files {
		kept, ok := renamed[listed.ID]
		if !ok {
			return refuse(room.ErrFile, "A message attachment is missing.")
		}
		files = append(files, kept)
	}
	sender := room.Actor{Kind: room.ActorUser, ID: room.PeerActor + installation, Name: strs.Filled(strings.TrimSpace(said.Name), called)}
	draft, err := policy.Say(found, said.Client, sender, said.Thread, said.Text, files)
	if err != nil {
		return ruled(err)
	}
	if _, _, err := v.post(ctx, found, draft, files); err != nil {
		return err
	}
	v.prepare(ctx, found.Binding(), "a peer message")
	return nil
}

// Sync processes an incoming host sync payload: handling acks, dropping unshared replicas, storing file chunks, ingesting rooms, and returning queued outbox operations.
func (v *Verbs) Sync(ctx context.Context, cfg *config.Config, raw json.RawMessage) (any, error) {
	var body syncBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, refuse(room.ErrInvalid, "Invalid sync payload.")
	}
	local, err := v.store.Authority(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.TrimSpace(body.Home) == "":
		return nil, refuse(room.ErrInvalid, "Sync payload is missing source host ID.")
	case body.Home == local:
		return nil, refuse(room.ErrInvalid, "An icebath instance cannot share rooms with itself.")
	}
	answer := syncAnswerBody{Installation: local, Rooms: []syncResult{}, Removed: []string{}, Outbox: []queuedOp{}}
	for _, answered := range body.Acks {
		if answered.Error == "" {
			if err := v.release(ctx, answered); err != nil {
				return nil, err
			}
		}
		if err := v.store.Answered(ctx, body.Home, answered.Op, answered.Error); err != nil {
			return nil, err
		}
	}
	for _, id := range body.Removed {
		dropped, err := v.store.DropReplica(ctx, id, body.Home)
		if err != nil {
			return nil, err
		}
		if dropped {
			answer.Removed = append(answer.Removed, id)
		}
	}
	for _, piece := range body.Files {
		data, err := base64.StdEncoding.DecodeString(piece.Data)
		if err != nil {
			continue
		}
		if err := v.store.TakeChunk(ctx, body.Home, room.Chunk{Room: piece.Room, Event: piece.Event, File: piece.File, SHA256: piece.SHA256,
			Offset: piece.Offset, Data: data}); err != nil {
			return nil, err
		}
	}
	for _, pushed := range body.Rooms {
		answer.Rooms = append(answer.Rooms, v.take(ctx, cfg, local, body, pushed))
	}
	ops, err := v.store.Queued(ctx, body.Home)
	if err != nil {
		return nil, err
	}
	carried := 0
	for _, op := range ops {
		out := queuedOp{ID: op.ID, Room: op.Room, Op: op.Op, Params: op.Params}
		if op.Op == room.OpSend {
			var said queuedSend
			if json.Unmarshal(op.Params, &said) == nil && len(said.Files) > 0 {
				ids := make([]string, len(said.Files))
				for i, file := range said.Files {
					ids[i] = file.ID
				}
				uploads, err := v.store.Uploads(ctx, op.Room, ids)
				if err != nil {
					if markErr := v.store.Answered(ctx, body.Home, op.ID, worded(err)); markErr != nil {
						return nil, markErr
					}
					continue
				}
				size := 0
				for _, upload := range uploads {
					size += len(upload.Data)
					out.Uploads = append(out.Uploads, queuedUpload{File: upload.File, Upload: upload.Upload,
						Data: base64.StdEncoding.EncodeToString(upload.Data)})
				}
				// Cap queued upload bytes per sync round to roughly one message size.
				if carried > 0 && carried+size > syncUploadBytes {
					break
				}
				carried += size
			}
		}
		answer.Outbox = append(answer.Outbox, out)
	}
	return answer, nil
}

// release frees local upload records for a replica message once acknowledged by the host.
func (v *Verbs) release(ctx context.Context, answered ack) error {
	ops, err := v.store.Outbox(ctx, answered.Room)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.ID != answered.Op || op.Op != room.OpSend {
			continue
		}
		var said queuedSend
		if json.Unmarshal(op.Params, &said) != nil {
			return nil
		}
		ids := make([]string, len(said.Files))
		for i, file := range said.Files {
			ids[i] = file.ID
		}
		return v.store.Taken(ctx, answered.Room, ids)
	}
	return nil
}

// take ingests a single room update from a host sync payload and optionally records attached work evidence.
func (v *Verbs) take(ctx context.Context, cfg *config.Config, local string, body syncBody, pushed pushedRoom) syncResult {
	result := syncResult{Room: pushed.Room}
	if own, err := v.store.Room(ctx, pushed.Room, true); err == nil {
		if own.Authority == local {
			result.Authority, result.Epoch = own.Authority, own.Epoch
			return result
		}
		// Revoke remote seats before Ingest replaces the demoted host room with a replica. Ingest sheds the local room state in the
		// transaction that writes the replica, so no reader sees the room missing in between.
		if err := v.runtime.Recall(ctx, own.ID); err != nil {
			result.Error = worded(err)
			return result
		}
	}
	// Decode events sequentially and stop on the first invalid payload, reporting the error.
	events := make([]room.Event, 0, len(pushed.Events))
	for _, sent := range pushed.Events {
		payload, err := room.Decode(sent.Kind, string(sent.Payload))
		if err != nil {
			result.Error = fmt.Sprintf("Invalid room event %d: %s", sent.Seq, worded(err))
			break
		}
		events = append(events, room.Event{Room: pushed.Room, Seq: sent.Seq, ID: sent.ID, Actor: sent.Actor, Epoch: sent.Epoch,
			Payload: payload, At: time.UnixMilli(sent.At)})
	}
	var disbanded time.Time
	if pushed.Disbanded > 0 {
		disbanded = time.UnixMilli(pushed.Disbanded)
	}
	// Ingest work evidence separately from log events so an evidence failure does not block log sync.
	stored, err := v.store.Ingest(ctx, room.Pushed{Room: pushed.Room, Name: pushed.Name, Members: pushed.Members, Authority: pushed.Authority,
		Epoch: pushed.Epoch, Latest: pushed.Latest, Events: events, Home: body.Home, Label: body.Label, URL: body.URL, Profile: cfg.Profile(),
		Status: string(pushed.Status), Disbanded: disbanded})
	if err != nil {
		result.Error = worded(err)
	} else {
		result.Stored = stored
	}
	copied, read := v.store.Replica(ctx, pushed.Room, true)
	if read != nil {
		return result
	}
	result.Stored, result.Copy = copied.Room.Latest, copied.Room.Created.UnixMilli()
	if pushed.Work == nil {
		return result
	}
	if err := v.store.TakeWork(ctx, pushed.Room, body.Home, *pushed.Work); err != nil {
		result.WorkError = worded(err)
		switch {
		case errors.Is(err, room.ErrInvalid):
			result.WorkStatus = room.SendInvalid
		case errors.Is(err, room.ErrAuthority), errors.Is(err, room.ErrChanged), errors.Is(err, room.ErrNoRoom):
			result.WorkStatus = room.SendRejected
		}
		return result
	}
	taken := ackOf(*pushed.Work)
	result.Work = &taken
	return result
}
