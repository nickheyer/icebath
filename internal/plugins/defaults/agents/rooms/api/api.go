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

// Programs reach the rooms over the HTTP API: they list the rooms, make one, read how one stands and its log, post a message to it and
// stop its work, each answered as JSON, and run any words of /rooms, answered as the text /rooms answers. Other icebaths reach it too:
// they seat the profiles of this one in their rooms and have them answer there, and sync the rooms they share with it
func Register(registry *api.Registry, verbs *server.Verbs, seated *seats.Seats) {
	registry.Register(served{verbs: verbs})
	registry.Register(reached{seats: seated, verbs: verbs})
}

// The verbs of the rooms as what answers their routes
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
		{Name: "rooms_command", Method: http.MethodPost, Path: "/api/rooms/command", Handle: s.answer(s.commanding)},
	}
}

// What a request of the rooms was refused for, which a program is told in plain words with the status of its kind
type refusal struct {
	status  int
	message string
}

func (f *refusal) Error() string { return f.message }

func refused(status int, message string, args ...any) *refusal {
	return &refusal{status: status, message: fmt.Sprintf(message, args...)}
}

// Status each kind of refusal of the rooms is answered with, a narrower kind before the wider one it is part of
var statuses = []struct {
	kind   *room.Refusal
	status int
}{
	{room.ErrClosed, http.StatusServiceUnavailable},
	{room.ErrNoFile, http.StatusNotFound},
	{room.ErrFileTaken, http.StatusConflict},
	{room.ErrQuota, http.StatusInsufficientStorage},
	{room.ErrNoRoom, http.StatusNotFound},
	{room.ErrNoTask, http.StatusNotFound},
	{room.ErrNoAsk, http.StatusNotFound},
	{room.ErrRoomTaken, http.StatusConflict},
	{room.ErrEventTaken, http.StatusConflict},
	{room.ErrTaskTaken, http.StatusConflict},
	{room.ErrChanged, http.StatusConflict},
	{room.ErrStaleTask, http.StatusConflict},
	{room.ErrTransition, http.StatusConflict},
	{room.ErrAuthority, http.StatusConflict},
	{room.ErrLeaseHeld, http.StatusConflict},
	{room.ErrStaleLease, http.StatusConflict},
	{room.ErrFull, http.StatusInsufficientStorage},
	{room.ErrInvalid, http.StatusBadRequest},
	{room.ErrFile, http.StatusBadRequest},
}

// Status the error is answered with when it is a refusal of the rooms, false for any other
func status(err error) (int, bool) {
	for _, coded := range statuses {
		if errors.Is(err, coded.kind) {
			return coded.status, true
		}
	}
	return 0, false
}

// What the verbs failed for as a program is told it: a refusal of the rooms under the status of its kind, in its own words; anything else
// as every route of the API answers it
func plain(err error) error {
	if code, ok := status(err); ok {
		return refused(code, "%s", err.Error())
	}
	return err
}

// Runs a handler of the routes of the rooms as the profile the request names, and answers what it was refused for in plain words, as
// programs that reach the rooms read them; anything else it failed for is answered as every route of the API answers it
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

// Whole number the query gives under the name, 0 when it gives none
func number(query url.Values, name string) (int64, error) {
	text := strings.TrimSpace(query.Get(name))
	if text == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, refused(http.StatusBadRequest, "The %s of the request is no whole number. Send it as one, such as %s=50.", name, name)
	}
	return n, nil
}

// Seconds since 1970 of a time the rooms keep, nil for none
func seconds(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return float64(at.UnixMilli()) / 1000
}

// A room as programs are told it: its members, its host and when it was made and changed, and how its work stands, with the replies not
// over, the approvals they wait on, what waits on the person and the discussion that paused when it is read whole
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

// A reply not over as programs are told it, with what Retry and Discard of the Rooms screen are fenced on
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

// An event of a log as programs are told it, what it holds in the shape the log keeps it in
func eventOf(event room.Event) map[string]any {
	return map[string]any{"room": event.Room, "seq": event.Seq, "id": event.ID, "kind": event.Kind(), "actor": event.Actor,
		"epoch": event.Epoch, "at": seconds(event.At), "payload": event.Payload}
}

// Lists the rooms, the one that changed last first, each with how its work stands at a glance: as many as the request's limit names, as
// many as one list gives for none, after as many as its offset names, the disbanded ones whose logs are kept too when it asks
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

// Makes a room of the name the request gives that seats the members it lists, each a profile by its name or an object with its profile
// and, where the request chooses them, its id, handle and name; the room that is there already when the request names it by its id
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
			// A name with a slash is a profile of a peer, the peer's own where nothing follows the slash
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

// Tells how the room stands whole, a disbanded one whose log is kept too when the request asks
func (s served) reading(w http.ResponseWriter, r *http.Request, from server.From) error {
	state, err := s.verbs.State(r.Context(), from, r.PathValue("room_id"), api.Flag(r.URL.Query().Get("disbanded"), false))
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(state, true)})
	return nil
}

// Tells events of the log of the room after the seq the request's after names, or its newest ones when it asks: as many as its limit
// names, as many as one read gives for none, of a disbanded room whose log is kept too when it asks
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

// Posts a message of the person to the room, which its members answer in turn: under the id the request gives it, so sending it again
// gives the message sent the first time, on the thread it names, called by the name it gives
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

// Stops the work of the room, under the id the request gives the stop where it gives one, so stopping again under it changes nothing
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

// Runs the words of /rooms the request sends: what they answered, or what they were refused for, the words not understood among them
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
