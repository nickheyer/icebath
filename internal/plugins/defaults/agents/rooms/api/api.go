package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Register adds the rooms routes to the HTTP API. Programs list rooms, create a room, read a room's status and log, post a message and
// stop a room's work, read and save a room's settings and change its members, each answered in JSON, and run any /rooms command,
// answered with the /rooms text. Other icebaths use these routes too: they seat this icebath's profiles in their rooms, have those
// profiles answer there, and sync shared rooms
func Register(registry *api.Registry, verbs *server.Verbs, seated *seats.Seats) {
	registry.Register(served{verbs: verbs})
	registry.Register(reached{seats: seated, verbs: verbs})
}

// served answers the user routes with the rooms verbs
type served struct {
	verbs *server.Verbs
}

func (s served) Routes() []api.Route {
	return []api.Route{
		{Name: "rooms_list", Method: http.MethodGet, Path: "/api/rooms", Handle: s.answer(s.listing)},
		{Name: "rooms_create", Method: http.MethodPost, Path: "/api/rooms", Handle: s.answer(s.making)},
		{Name: "rooms_state", Method: http.MethodGet, Path: "/api/rooms/{room_id}", Handle: s.answer(s.reading)},
		{Name: "rooms_log", Method: http.MethodGet, Path: "/api/rooms/{room_id}/log", Handle: s.answer(s.logging)},
		{Name: "rooms_send", Method: http.MethodPost, Path: "/api/rooms/{room_id}/messages", Handle: s.answer(s.sending)},
		{Name: "rooms_stop", Method: http.MethodPost, Path: "/api/rooms/{room_id}/stop", Handle: s.answer(s.stopping)},
		{Name: "rooms_settings", Method: http.MethodGet, Path: "/api/rooms/{room_id}/settings", Handle: s.answer(s.settling)},
		{Name: "rooms_configure", Method: http.MethodPost, Path: "/api/rooms/{room_id}/settings", Handle: s.answer(s.configuring)},
		{Name: "rooms_members", Method: http.MethodPost, Path: "/api/rooms/{room_id}/members", Handle: s.answer(s.reseating)},
		{Name: "rooms_command", Method: http.MethodPost, Path: "/api/rooms/command", Handle: s.answer(s.commanding)},
	}
}

// refusal is a refused rooms request: the HTTP status for the answer and the plain words that a program reads
type refusal struct {
	status  int
	message string
}

func (f *refusal) Error() string { return f.message }

func refused(status int, message string, args ...any) *refusal {
	return &refusal{status: status, message: fmt.Sprintf(message, args...)}
}

// statuses maps each rooms store refusal, and the busy store error, to the HTTP status for the answer. Each narrower refusal comes
// before its wider refusal, because status takes the first match
var statuses = []struct {
	kind   error
	status int
}{
	{room.ErrBusy, http.StatusServiceUnavailable},
	{room.ErrClosed, http.StatusServiceUnavailable},
	{room.ErrProbe, http.StatusServiceUnavailable},
	{room.ErrOwner, http.StatusForbidden},
	{room.ErrReauthorize, http.StatusForbidden},
	{room.ErrGrant, http.StatusForbidden},
	{room.ErrGap, http.StatusConflict},
	{room.ErrRegression, http.StatusConflict},
	{room.ErrNoShare, http.StatusNotFound},
	{room.ErrReplica, http.StatusConflict},
	{room.ErrNoFile, http.StatusNotFound},
	{room.ErrFileTaken, http.StatusConflict},
	{room.ErrQuota, http.StatusInsufficientStorage},
	{room.ErrDamaged, http.StatusInternalServerError},
	{room.ErrExpired, http.StatusGone},
	{room.ErrNoRoom, http.StatusNotFound},
	{room.ErrNoTask, http.StatusNotFound},
	{room.ErrNoAsk, http.StatusNotFound},
	{room.ErrRoomTaken, http.StatusConflict},
	{room.ErrEventTaken, http.StatusConflict},
	{room.ErrTaskTaken, http.StatusConflict},
	{room.ErrFiles, http.StatusConflict},
	{room.ErrMembersChanged, http.StatusConflict},
	{room.ErrChanged, http.StatusConflict},
	{room.ErrStaleTask, http.StatusConflict},
	{room.ErrTransition, http.StatusConflict},
	{room.ErrHeldGrants, http.StatusConflict},
	{room.ErrMembersBusy, http.StatusConflict},
	{room.ErrMemberLead, http.StatusConflict},
	{room.ErrAuthority, http.StatusConflict},
	{room.ErrLeaseHeld, http.StatusConflict},
	{room.ErrStaleLease, http.StatusConflict},
	{room.ErrOwedFull, http.StatusInsufficientStorage},
	{room.ErrFull, http.StatusInsufficientStorage},
	{room.ErrMemberIdentity, http.StatusBadRequest},
	{room.ErrMemberPeer, http.StatusBadRequest},
	{room.ErrInvalid, http.StatusBadRequest},
	{room.ErrFile, http.StatusBadRequest},
}

// status returns the HTTP status for a rooms refusal, or false when the error is not a rooms refusal
func status(err error) (int, bool) {
	for _, coded := range statuses {
		if errors.Is(err, coded.kind) {
			return coded.status, true
		}
	}
	return 0, false
}

// plain turns a rooms refusal from the verbs into a refusal with the status from statuses and the refusal words. It returns any other
// error unchanged, and the API answers that error the way it answers every route
func plain(err error) error {
	if code, ok := status(err); ok {
		return refused(code, "%s", err.Error())
	}
	return err
}

// answer runs a rooms route handler for the profile that the request sets. A refusal goes back in plain words with its status, in the
// shape that programs read from the rooms routes, and the API answers any other failure the way it answers every route
func (s served) answer(handle func(w http.ResponseWriter, r *http.Request, from server.From) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		err := handle(w, r, server.From{Profile: cfg.Profile()})
		if told, ok := errors.AsType[*refusal](err); ok {
			api.Write(w, told.status, map[string]any{"error": told.message})
			return nil
		}
		return err
	}
}

// number reads the named query value as a whole number, and returns 0 when the query has no such value
func number(query url.Values, name string) (int64, error) {
	text := strings.TrimSpace(query.Get(name))
	if text == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, refused(http.StatusBadRequest, "The request's %s is not a whole number. Send a value such as %s=50.", name, name)
	}
	return n, nil
}

// seconds returns a stored room time in seconds since 1970, or nil when the time is zero
func seconds(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return float64(at.UnixMilli()) / 1000
}

// roomOf returns the room for programs: its members, its host, when it was made and last changed, and its work state. With whole set,
// it also lists the replies that are not over, the approvals that block those replies, the items that wait on the user and the paused
// discussion
func roomOf(state server.State, whole bool) map[string]any {
	found := state.Room
	counts := make(map[string]int, len(state.Standing.Counts))
	for standing, n := range state.Standing.Counts {
		counts[standing] = n
	}
	standing := map[string]any{"running": state.Standing.Held, "working": state.Working(), "blocked": state.Blocked(),
		"stalled": state.Stall.Stalled, "waiting": state.Waiting(), "counts": counts, "error": strs.Nullable(state.Stall.Error)}
	if whole {
		tasks := make([]map[string]any, len(state.Tasks))
		for i, task := range state.Tasks {
			tasks[i] = taskOf(task)
		}
		asks := make([]map[string]any, len(state.Asks))
		for i, ask := range state.Asks {
			asks[i] = map[string]any{"member": ask.Member, "task": ask.Task, "generation": ask.Generation, "request": ask.Request,
				"command": strs.Nullable(ask.Command), "reason": strs.Nullable(ask.Reason), "title": strs.Nullable(ask.Title),
				"choices": strs.List(ask.Choices), "asked_at": seconds(ask.Asked), "deadline_at": seconds(ask.Deadline),
				"choice": strs.Nullable(ask.Choice)}
		}
		waiting := state.Pending()
		pending := make([]map[string]any, len(waiting))
		for i, item := range waiting {
			pending[i] = map[string]any{"task": item.Task, "member": strs.Nullable(item.Member), "status": item.Status,
				"reason": strs.Nullable(item.Reason), "retry": item.Retry, "discard": item.Discard, "generation": item.Generation,
				"cancels": item.Cancels, "since": seconds(item.Since)}
		}
		standing["tasks"], standing["approvals"], standing["pending"] = tasks, asks, pending
		standing["pause"] = map[string]any{"discussion": strs.Nullable(state.Pause.Discussion), "thread": strs.Nullable(state.Pause.Thread),
			"grants": state.Pause.Grants, "most": room.MaxContinues, "paused": state.Pause.Paused}
	}
	links := map[string]any{}
	for member, kept := range state.Links {
		links[member] = map[string]any{"url": kept.URL, "status": kept.Status, "error": strs.Nullable(kept.Error)}
	}
	shares := make([]map[string]any, len(state.Shares))
	for i, share := range state.Shares {
		shares[i] = map[string]any{"peer": share.Peer, "profile": share.Profile, "pushed": share.Pushed, "removing": share.Removing,
			"error": strs.Nullable(share.Error), "synced_at": seconds(share.Synced)}
	}
	out := map[string]any{"id": found.ID, "name": found.Name, "members": found.Members, "authority": found.Authority, "epoch": found.Epoch,
		"revision": found.Revision, "latest": found.Latest, "created_at": seconds(found.Created), "updated_at": seconds(found.Updated),
		"disbanded_at": seconds(found.Disbanded), "here": state.Here, "status": standing, "links": links, "shares": shares,
		"replica": state.Replica != nil}
	if copied := state.Replica; copied != nil {
		out["home"], out["home_url"], out["synced_at"], out["queued"] = copied.Label, copied.URL, seconds(copied.Synced), state.Queued
	}
	return out
}

// taskOf returns a reply that is not over for programs, with the generation and cancel count that fence Retry and Discard on the Rooms
// screen
func taskOf(task room.Task) map[string]any {
	reason, failure, retryable := "", "", false
	if task.Result != nil {
		reason, failure, retryable = task.Result.Reason, task.Result.Error, task.Result.Retryable
	}
	return map[string]any{"id": task.Task, "room": task.Room, "thread": task.Thread, "turn": task.Turn, "member": task.Work.Member,
		"status": task.Status, "generation": task.Generation, "cancels": task.Cancels, "source": task.Work.Source,
		"created_at": seconds(task.Created), "updated_at": seconds(task.Updated), "started_at": seconds(task.Started),
		"ended_at": seconds(task.Finished), "lost_at": seconds(task.Lost), "reason": strs.Nullable(reason),
		"error": strs.Nullable(failure), "retryable": retryable}
}

// eventOf returns a log event for programs, with its payload in the stored shape
func eventOf(event room.Event) map[string]any {
	return map[string]any{"room": event.Room, "seq": event.Seq, "id": event.ID, "kind": event.Kind(), "actor": event.Actor,
		"epoch": event.Epoch, "at": seconds(event.At), "payload": event.Payload}
}

// listing lists the rooms with their work summary, the most recently changed room first. The limit query value caps the count, and zero
// means the largest page. The offset value skips that many rooms first, and disbanded set to true adds the disbanded rooms with kept
// logs
func (s served) listing(w http.ResponseWriter, r *http.Request, from server.From) error {
	query := r.URL.Query()
	limit, err := number(query, "limit")
	if err != nil {
		return err
	}
	offset, err := number(query, "offset")
	if err != nil {
		return err
	}
	states, more, err := s.verbs.List(r.Context(), from, api.Flag(query.Get("disbanded"), false), int(limit), int(offset))
	if err != nil {
		return plain(err)
	}
	listed := make([]map[string]any, len(states))
	for i, state := range states {
		listed[i] = roomOf(state, false)
	}
	api.Write(w, http.StatusOK, map[string]any{"rooms": listed, "more": more})
	return nil
}

// making creates a room with the requested name and members. Each member is a profile name, a peer/profile name for a remote profile, or
// an object with the profile and, where the request sets them, the id, handle and name. When the request gives an existing room id,
// making returns that room
func (s served) making(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		ID      string            `json:"id"`
		Name    string            `json:"name"`
		Members []json.RawMessage `json:"members"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	members := make([]room.Member, len(body.Members))
	for i, raw := range body.Members {
		var profile string
		if json.Unmarshal(raw, &profile) == nil {
			members[i] = room.Member{Profile: profile}
			// A name with a slash is a remote profile, written peer/profile. An empty part after the slash means the default profile at
			// that peer
			if peer, there, remote := strings.Cut(strings.TrimSpace(profile), "/"); remote {
				members[i] = room.Member{Peer: &room.Peer{Name: peer, Profile: there}}
			}
			continue
		}
		if err := json.Unmarshal(raw, &members[i]); err != nil {
			return refused(http.StatusBadRequest, "The %s member of the request is neither the name of a profile nor an object with its "+
				"profile. Send each member as one of those.", strs.Place(i+1))
		}
	}
	made, fresh, err := s.verbs.Create(r.Context(), from, room.Spec{ID: body.ID, Name: body.Name, Members: members})
	if err != nil {
		return plain(err)
	}
	state, err := s.verbs.State(r.Context(), from, made.ID, true)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(state, false), "existed": !fresh})
	return nil
}

// reading returns the full room state. With disbanded set to true, it also reads a disbanded room with a kept log
func (s served) reading(w http.ResponseWriter, r *http.Request, from server.From) error {
	state, err := s.verbs.State(r.Context(), from, r.PathValue("room_id"), api.Flag(r.URL.Query().Get("disbanded"), false))
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(state, true)})
	return nil
}

// logging returns room log events after the seq in the after query value, or the newest events when newest is true. The limit value
// caps the count, and zero means the largest page. With disbanded set to true, it also reads a disbanded room with a kept log
func (s served) logging(w http.ResponseWriter, r *http.Request, from server.From) error {
	query := r.URL.Query()
	after, err := number(query, "after")
	if err != nil {
		return err
	}
	limit, err := number(query, "limit")
	if err != nil {
		return err
	}
	page, err := s.verbs.Log(r.Context(), from, r.PathValue("room_id"), after, int(limit), api.Flag(query.Get("newest"), false),
		api.Flag(query.Get("disbanded"), false))
	if err != nil {
		return plain(err)
	}
	events := make([]map[string]any, len(page.Events))
	for i, event := range page.Events {
		events[i] = eventOf(event)
	}
	api.Write(w, http.StatusOK, map[string]any{"events": events, "cursor": page.Cursor, "latest": page.Latest, "more": page.More,
		"authority": page.Authority, "epoch": page.Epoch})
	return nil
}

// sending posts a user message to the room for its members to answer in turn. The message uses the request id, so a repeat with that id
// returns the message sent the first time. The request also sets the thread and the author name
func (s served) sending(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		ID     string      `json:"id"`
		Thread string      `json:"thread"`
		Name   string      `json:"name"`
		Text   string      `json:"text"`
		Files  []room.File `json:"files"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	event, replayed, err := s.verbs.Send(r.Context(), from, r.PathValue("room_id"), body.ID, body.Thread, body.Name, body.Text, body.Files)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"event": eventOf(event), "existed": replayed})
	return nil
}

// stopping stops the room's work under the request's stop id when the request has a stop id, so a repeated stop with that id changes
// nothing
func (s served) stopping(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		ID string `json:"id"`
	}
	if r.ContentLength != 0 {
		if err := api.Decode(w, r, &body); err != nil {
			return err
		}
	}
	event, stopped, replayed, err := s.verbs.Stop(r.Context(), from, r.PathValue("room_id"), body.ID)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"event": eventOf(event), "stopped": stopped, "existed": replayed})
	return nil
}

// settingsOf returns the room settings for programs, with no lead as null
func settingsOf(settings room.Settings) map[string]any {
	return map[string]any{"purpose": settings.Purpose, "notes": settings.Notes, "routing": settings.Routing,
		"lead": strs.Nullable(settings.Lead)}
}

// settling returns the room settings, the default ones for a room that never saved any
func (s served) settling(w http.ResponseWriter, r *http.Request, from server.From) error {
	settings, err := s.verbs.Settings(r.Context(), from, r.PathValue("room_id"))
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"settings": settingsOf(settings)})
	return nil
}

// configuring saves the room settings under the request id, so a repeat with that id returns the settings saved the first time. A
// routing or a lead the request leaves out keeps the value the room has, and an empty purpose or empty notes clear them
func (s served) configuring(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		ID      string  `json:"id"`
		Purpose string  `json:"purpose"`
		Notes   string  `json:"notes"`
		Routing *string `json:"routing"`
		Lead    *string `json:"lead"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	saved, event, replayed, err := s.verbs.Configure(r.Context(), from, r.PathValue("room_id"), body.ID, body.Purpose, body.Notes,
		body.Routing, body.Lead)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"settings": settingsOf(saved), "event": eventOf(event), "existed": replayed})
	return nil
}

// reseating replaces the room members under the request id, against the room revision the request was made from, while no work goes
// on in the room. Each member is an object in the shape the room lists it in, and a repeat with that id returns the room as it is
func (s served) reseating(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		ID       string        `json:"id"`
		Revision int64         `json:"revision"`
		Members  []room.Member `json:"members"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	edited, replayed, err := s.verbs.EditMembers(r.Context(), from, r.PathValue("room_id"), body.ID, body.Revision, body.Members)
	if err != nil {
		return plain(err)
	}
	state, err := s.verbs.State(r.Context(), from, edited.ID, true)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(state, false), "existed": replayed})
	return nil
}

// commanding runs the /rooms words in the request and returns their output. A refusal, and words that /rooms does not understand, come
// back as a refused request
func (s served) commanding(w http.ResponseWriter, r *http.Request, from server.From) error {
	var body struct {
		Words string `json:"words"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	said, ok, err := s.verbs.Run(r.Context(), from, body.Words)
	if err != nil {
		code, kinded := status(err)
		if !kinded {
			code = http.StatusBadRequest
		}
		return refused(code, "%s", err.Error())
	}
	if !ok {
		return refused(http.StatusBadRequest, "%s", said)
	}
	api.Write(w, http.StatusOK, map[string]any{"output": said})
	return nil
}
