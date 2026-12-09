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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How the rooms hosted here are synced with the peers they are shared with
const (
	// Pause between two syncs of every peer
	syncEvery = time.Second
	// Longest one exchange with a peer takes
	syncWait = 60 * time.Second
	// Events of one room one sync carries
	syncEvents = 100
	// Bytes of the files a peer asked for one sync carries, and of the files of the changes a peer answers one sync with
	syncFileBytes   = 3_000_000
	syncUploadBytes = room.MaxMessageBytes
	// Exchanges one sync with a peer runs back to back while it has more to move
	syncRounds = 64
	// Most bytes of the answer of a peer to a sync
	syncAnswer = 64 << 20
)

// One peer of one profile some rooms are shared with
type target struct {
	profile, peer string
}

// An answer to a change a peer queued, which the next sync carries to it
type ack struct {
	Op    string `json:"op"`
	Room  string `json:"room"`
	Error string `json:"error,omitempty"`
}

// A file of a room a peer asked for, sent a piece each sync
type sending struct {
	room, event string
	file        room.File
	digest      string
	data        []byte
	offset      int
}

// The syncs of the rooms this installation hosts with the peers they are shared with, every second while the server runs: each sends the
// events a peer does not keep yet, how the work of each room stands, what this installation was doing in it once the peer keeps the
// events that record follows, the rooms it is to drop, the answers to the changes it queued and the pieces of the files it asked for,
// and takes the changes its people queued since
type Pump struct {
	verbs *Verbs
	wake  chan struct{}
	// The syncs with peers going on, which a stop of the service waits for
	group sync.WaitGroup

	mu sync.Mutex
	// Peers a sync goes on with now, answers owed to each, and files on their way to each
	syncing map[target]bool
	acks    map[target][]ack
	sending map[target][]*sending
	// Records of the work of rooms staged for each peer's copies, by room, which the next exchange with that peer carries
	staged map[target]map[string]room.Evidence
}

// The pump starts no runs of its own
func (p *Pump) Sources() []runner.Source {
	return nil
}

// The syncs of the shared rooms as a service of this icebath
func (p *Pump) Service() runner.Service {
	return runner.Service{Name: "rooms.sync", Title: "Shared rooms", About: "Syncs locally hosted rooms with their share peers",
		Limit: syncWait + time.Second}
}

// Syncs the shared rooms every second while the service runs, sooner when woken, until the context ends, which ends the syncs going on
// too: they are waited for before it returns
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

// Has the next sync go now
func (p *Pump) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Starts a sync with every peer some room is shared with that no sync goes on with yet
func (p *Pump) round(ctx context.Context) {
	shares, err := p.verbs.store.Shares(ctx, "")
	if err != nil {
		if !errors.Is(err, room.ErrClosed) {
			log.Warn().Err(err).Msg("The rooms shared with peers could not be listed")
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

// Syncs with one peer until nothing is left to move. A failure is noted on every share with it, and tried again at the next round
func (p *Pump) sync(ctx context.Context, t target) {
	for range syncRounds {
		more, err := p.once(ctx, t)
		if err != nil {
			if ctx.Err() == nil {
				log.Debug().Str("peer", t.peer).Str("profile", t.profile).Err(err).Msg("A sync of shared rooms with a peer failed")
				if marked := p.verbs.store.Unsynced(ctx, t.profile, t.peer, strs.Full(err.Error())); marked != nil {
					log.Warn().Err(marked).Msg("A failed sync of shared rooms could not be noted")
				}
			}
			return
		}
		if !more {
			return
		}
	}
}

// One sync of a room as it goes to a peer
type pushedRoom struct {
	Room      string        `json:"room"`
	Name      string        `json:"name"`
	Members   []room.Member `json:"members"`
	Authority string        `json:"authority"`
	Epoch     int64         `json:"epoch"`
	Latest    int64         `json:"latest"`
	Events    []pushedEvent `json:"events"`
	// How its work stands, as Told. None for a disbanded room
	Status json.RawMessage `json:"status,omitempty"`
	// The record of what the home was doing in it, staged for the peer's copy, none while no record goes with this sync
	Work *room.Evidence `json:"work,omitempty"`
	// When it was disbanded in milliseconds since 1970, 0 while it lives
	Disbanded int64 `json:"disbanded"`
}

// One event of a log as it goes to a peer, what it holds as its JSON
type pushedEvent struct {
	Seq     int64           `json:"seq"`
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Actor   room.Actor      `json:"actor"`
	Epoch   int64           `json:"epoch"`
	Payload json.RawMessage `json:"payload"`
	At      int64           `json:"at"`
}

// A piece of a file a peer asked for
type pushedFile struct {
	Room   string    `json:"room"`
	Event  string    `json:"event"`
	File   room.File `json:"file"`
	SHA256 string    `json:"sha256"`
	Offset int64     `json:"offset"`
	Data   string    `json:"data"`
}

// One sync as a peer takes it
type syncBody struct {
	// This installation as a host of rooms, what it calls itself, and the address its profiles are reached at
	Home    string       `json:"home"`
	Label   string       `json:"label"`
	URL     string       `json:"url"`
	Rooms   []pushedRoom `json:"rooms"`
	Removed []string     `json:"removed"`
	Acks    []ack        `json:"acks"`
	Files   []pushedFile `json:"files"`
}

// What the peer answered one room of a sync: the seq it keeps, its refusal, or that it hosts the room at a later epoch
type syncResult struct {
	Room      string `json:"room"`
	Stored    int64  `json:"stored"`
	Error     string `json:"error,omitempty"`
	Authority string `json:"authority,omitempty"`
	Epoch     int64  `json:"epoch,omitempty"`
	// When the copy the peer keeps of the room was made, in milliseconds since 1970, 0 while it keeps none. A copy made again is reached
	// by another route, so a record of work it took before goes to it again
	Copy int64 `json:"copy,omitempty"`
	// The record of work the sync carried as the peer took it, or why it did not and the delivery status that refusal gives the record
	Work       *workAck `json:"work,omitempty"`
	WorkError  string   `json:"work_error,omitempty"`
	WorkStatus string   `json:"work_status,omitempty"`
}

// What a peer answers of a record of the work of a room it took: the record by its room, host, epoch, revision, digest and hosts. It
// tells that the record arrived and grants nothing
type workAck struct {
	Room      string `json:"room"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	Revision  int64  `json:"revision"`
	Digest    string `json:"digest"`
	Lineage   string `json:"lineage"`
}

// The answer that taking the record gives
func ackOf(evidence room.Evidence) workAck {
	return workAck{Room: evidence.Room, Authority: evidence.Authority, Epoch: evidence.Epoch, Revision: evidence.Revision,
		Digest: evidence.Digest, Lineage: evidence.Lineage}
}

// The route a peer's copy of a room is reached by, which changes when the copy is made again
func copyRoute(made int64) string {
	return "copy-" + strconv.FormatInt(made, 10)
}

// A change the people of a peer queued on a room, with the files of a message it sends
type queuedOp struct {
	ID      string          `json:"id"`
	Room    string          `json:"room"`
	Op      string          `json:"op"`
	Params  json.RawMessage `json:"params"`
	Uploads []queuedUpload  `json:"uploads,omitempty"`
}

// A file of a queued message, with its bytes
type queuedUpload struct {
	File   room.File `json:"file"`
	Upload string    `json:"upload"`
	Data   string    `json:"data"`
}

// What a peer answers a sync
type syncAnswerBody struct {
	Installation string       `json:"installation"`
	Rooms        []syncResult `json:"rooms"`
	Removed      []string     `json:"removed"`
	Outbox       []queuedOp   `json:"outbox"`
}

// What this installation calls itself toward its peers: the name of the computer, and the profile where it is not the default one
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

// One exchange with the peer: the shared rooms, the answers owed and the pieces of files sent, and what it answered taken in; whether
// it has more to move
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
	// The records staged for the peer go with this exchange, and come back for the next one unless it carried them across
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
		// The record staged for the peer's copy goes while the room is hosted at the host and epoch it was staged under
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

// Takes in what the peer answered of one room: the seq it keeps, its refusal, or a later host of the room, to whom this installation
// gives the room up, the room no longer shared from here and the seats it gave members of other icebaths taken back. A disbanded room
// the peer keeps whole is no longer shared
func (p *Pump) settle(ctx context.Context, t target, result syncResult, latest int64, disbanded bool) error {
	v := p.verbs
	if result.Authority != "" {
		demoted, err := v.store.Demote(ctx, result.Room, result.Authority, result.Epoch)
		if err != nil {
			log.Warn().Str("room", result.Room).Str("peer", t.peer).Err(err).
				Msg("A peer hosts a shared room at a later epoch, and the room could not be given up to it")
			return v.store.Synced(ctx, result.Room, t.profile, t.peer, result.Stored, strs.Full(err.Error()))
		}
		log.Info().Str("room", demoted.ID).Str("authority", demoted.Authority).Int64("epoch", demoted.Epoch).
			Msg("A room hosted here was taken over by another icebath, so it is given up to it")
		// The room is given up either way. Seats that could not be taken back here are taken back before its copy takes its place
		if err := v.runtime.Recall(ctx, demoted.ID); err != nil {
			log.Warn().Str("room", demoted.ID).Str("authority", demoted.Authority).Err(err).
				Msg("The seats a room given up to another icebath gave members of other icebaths could not be taken back")
		}
		v.runtime.Wake()
		return nil
	}
	if result.Error == "" && disbanded && result.Stored >= latest {
		return v.store.Unshared(ctx, result.Room, t.profile, t.peer)
	}
	return v.store.Synced(ctx, result.Room, t.profile, t.peer, result.Stored, result.Error)
}

// Takes in what the peer answered of the record of work the exchange carried for one room, as the delivery status of that record over
// the route of the peer's copy: taken when the peer took that very record, the status the peer gave a record it refused, and the wrong
// answer when it took another. A record the peer did not judge stays waiting. Then stages the record the copy is to get next, which the
// next exchange carries once the copy keeps the log through the event the record follows. A room the peer hosts at a later epoch and one
// the peer keeps no copy of stage nothing. Whether a record waits for the next exchange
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
				log.Warn().Str("room", result.Room).Str("peer", t.peer).Err(err).Msg("How a peer took a room's work record could not be noted")
			}
		}
	}
	record, ready, err := v.store.Stage(ctx, result.Room, installation, route, result.Stored)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, room.ErrClosed) {
			log.Debug().Str("room", result.Room).Str("peer", t.peer).Err(err).Msg("A room's work record could not be staged for a peer")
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

// The records staged for the peer, made the first time. The caller holds the lock
func (p *Pump) stagedFor(t target) map[string]room.Evidence {
	if p.staged == nil {
		p.staged = map[target]map[string]room.Evidence{}
	}
	if p.staged[t] == nil {
		p.staged[t] = map[string]room.Evidence{}
	}
	return p.staged[t]
}

// Gives back the records staged for the peer that an exchange took and did not carry across, behind any staged since. The caller holds
// the lock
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

// Makes one change the people of the peer queued on a room shared with it, as a person of that peer: a message with its files, a new
// name, a stop, a discussion let go on, an answer to an approval, a reply tried again or let go, the room disbanded. Or a file it asked
// for, sent with the next syncs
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
			return refuse(room.ErrInvalid, "The change is not valid.")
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
		return refuse(room.ErrInvalid, "A room takes no change %s.", op.Op)
	}
	return err
}

// Posts a message the people of a peer queued, as a person of that peer, its files kept in the room under ids of this installation
func (p *Pump) sendFrom(ctx context.Context, installation, called string, op queuedOp) error {
	v := p.verbs
	var said queuedSend
	if err := json.Unmarshal(op.Params, &said); err != nil {
		return refuse(room.ErrInvalid, "The message is not valid.")
	}
	found, err := v.own(ctx, op.Room, false)
	if err != nil {
		return err
	}
	renamed := map[string]room.File{}
	for _, upload := range op.Uploads {
		data, err := base64.StdEncoding.DecodeString(upload.Data)
		if err != nil {
			return refuse(room.ErrFile, "One of the message's files arrived incomplete.")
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
			return refuse(room.ErrFile, "One of the message's files is missing.")
		}
		files = append(files, kept)
	}
	sender := room.Actor{Kind: room.ActorUser, ID: "peer:" + installation, Name: strs.Filled(strings.TrimSpace(said.Name), called)}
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

// Takes one sync of a home that shares rooms with the profile: the answers to the changes queued here, the rooms to drop, the pieces of
// files asked for, then each room kept as a copy, and answers the seq kept of each, the rooms dropped and the changes queued since
func (v *Verbs) Sync(ctx context.Context, cfg *config.Config, raw json.RawMessage) (any, error) {
	var body syncBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, refuse(room.ErrInvalid, "The sync is not valid.")
	}
	local, err := v.store.Authority(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.TrimSpace(body.Home) == "":
		return nil, refuse(room.ErrInvalid, "The sync has no source icebath.")
	case body.Home == local:
		return nil, refuse(room.ErrInvalid, "An icebath does not share rooms with itself.")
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
				// A sync answers the files of the messages queued up to what one message takes, the rest at the next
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

// Lets go of the files uploaded here for a message the home took, once it answered the change that sent it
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

// Keeps one room of a sync as a copy, for the profile the home shares it with. What to answer of it
func (v *Verbs) take(ctx context.Context, cfg *config.Config, local string, body syncBody, pushed pushedRoom) syncResult {
	result := syncResult{Room: pushed.Room}
	if own, err := v.store.Room(ctx, pushed.Room, true); err == nil {
		if own.Authority == local {
			result.Authority, result.Epoch = own.Authority, own.Epoch
			return result
		}
		// A room this installation gave up is kept from here on as the copy its new host shares, once each seat it gave a member of
		// another icebath is taken back or owed to be, as the room's links go with it and no grant of a seat may go unrevoked
		if err := v.runtime.Recall(ctx, own.ID); err != nil {
			result.Error = worded(err)
			return result
		}
		if err := v.store.Shed(ctx, own.ID); err != nil {
			result.Error = worded(err)
			return result
		}
	}
	// The events up to one that does not read are kept, and the home is told why the rest were not
	events := make([]room.Event, 0, len(pushed.Events))
	for _, sent := range pushed.Events {
		payload, err := room.Decode(sent.Kind, string(sent.Payload))
		if err != nil {
			result.Error = fmt.Sprintf("The room's event %d is not valid: %s", sent.Seq, worded(err))
			break
		}
		events = append(events, room.Event{Room: pushed.Room, Seq: sent.Seq, ID: sent.ID, Actor: sent.Actor, Epoch: sent.Epoch,
			Payload: payload, At: time.UnixMilli(sent.At)})
	}
	var disbanded time.Time
	if pushed.Disbanded > 0 {
		disbanded = time.UnixMilli(pushed.Disbanded)
	}
	// The record of the work goes in apart from the log, once the log it follows is in, so a record the copy refuses never holds the log
	// back and the home is told about each on its own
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
