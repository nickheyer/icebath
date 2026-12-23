package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Register mounts user-facing JSON room endpoints and peer federation endpoints on the HTTP API.
func Register(registry *api.Registry, verbs *server.Verbs, seated *seats.Seats) {
	registry.Register(served{verbs: verbs})
	registry.Register(reached{seats: seated, verbs: verbs})
}

// HTTP API handler backed by rooms server.Verbs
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
		{Name: "rooms_uploads", Method: http.MethodGet, Path: "/api/rooms/{room_id}/uploads", Handle: s.answer(s.staging)},
		{Name: "rooms_upload", Method: http.MethodPost, Path: "/api/rooms/{room_id}/uploads", Handle: s.answer(s.uploading)},
		{Name: "rooms_withdraw", Method: http.MethodDelete, Path: "/api/rooms/{room_id}/uploads/{upload_id}",
			Handle: s.answer(s.withdrawing)},
		{Name: "rooms_files", Method: http.MethodGet, Path: "/api/rooms/{room_id}/files", Handle: s.answer(s.filing)},
		{Name: "rooms_download", Method: http.MethodGet, Path: "/api/rooms/{room_id}/files/{file_id}", Handle: s.answer(s.downloading)},
		{Name: "rooms_command", Method: http.MethodPost, Path: "/api/rooms/command", Handle: s.answer(s.commanding)},
	}
}

// Structured HTTP error returned by rooms routes
type refusal struct {
	status  int
	message string
}

func (f *refusal) Error() string { return f.message }

func refused(status int, message string, args ...any) *refusal {
	return &refusal{status: status, message: fmt.Sprintf(message, args...)}
}

// Maps store errors to HTTP status codes. Narrower errors come before broader ones.
var statuses = []struct {
	kind   error
	status int
}{
	{room.ErrBusy, http.StatusServiceUnavailable},
	{room.ErrPaused, http.StatusServiceUnavailable},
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
	{room.ErrUncopied, http.StatusGone},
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

// Returns the HTTP status for a rooms error, or false if unmapped.
func status(err error) (int, bool) {
	for _, coded := range statuses {
		if errors.Is(err, coded.kind) {
			return coded.status, true
		}
	}
	return 0, false
}

// Converts a mapped rooms error into a *refusal with its HTTP status. Other errors pass through unchanged.
func plain(err error) error {
	if code, ok := status(err); ok {
		return refused(code, "%s", err.Error())
	}
	return err
}

// Wraps a route handler to serialize *refusal errors as JSON {"error": ...} responses.
func (s served) answer(handle func(w http.ResponseWriter, r *http.Request, from server.From) error) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		err := handle(w, r, server.From{Profile: cfg.Profile(), API: true})
		if told, ok := errors.AsType[*refusal](err); ok {
			api.Write(w, told.status, map[string]any{"error": told.message})
			return nil
		}
		return err
	}
}

// Parses an optional integer query parameter, defaulting to 0 when absent.
func number(query url.Values, name string) (int64, error) {
	text := strings.TrimSpace(query.Get(name))
	if text == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, refused(http.StatusBadRequest, "Query parameter %s must be an integer, such as %s=50.", name, name)
	}
	return n, nil
}

// Formats a timestamp as Unix epoch seconds, or nil if zero.
func seconds(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return float64(at.UnixMilli()) / 1000
}

// Serializes room metadata and work status for JSON responses, optionally including active tasks, approvals, pending items, and pause state,
// with reasons in the caller's language.
func roomOf(ctx context.Context, state server.State, whole bool) map[string]any {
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
			tasks[i] = taskOf(ctx, task)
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
				"reason": strs.Nullable(item.Reason), "reason_words": strs.Nullable(server.ReasonWords(ctx, item.Reason)),
				"retry": item.Retry, "discard": item.Discard, "generation": item.Generation, "cancels": item.Cancels,
				"since": seconds(item.Since)}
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

// Serializes an active or pending task, including generation and cancel count used to fence Retry and Discard requests, with its reason
// in the caller's language.
func taskOf(ctx context.Context, task room.Task) map[string]any {
	reason, failure, retryable := "", "", false
	if task.Result != nil {
		reason, failure, retryable = task.Result.Reason, task.Result.Error, task.Result.Retryable
	}
	return map[string]any{"id": task.Task, "room": task.Room, "thread": task.Thread, "turn": task.Turn, "member": task.Work.Member,
		"status": task.Status, "generation": task.Generation, "cancels": task.Cancels, "source": task.Work.Source,
		"created_at": seconds(task.Created), "updated_at": seconds(task.Updated), "started_at": seconds(task.Started),
		"ended_at": seconds(task.Finished), "lost_at": seconds(task.Lost), "reason": strs.Nullable(reason),
		"reason_words": strs.Nullable(server.ReasonWords(ctx, reason)), "error": strs.Nullable(failure), "retryable": retryable}
}

// Serializes a room log event for JSON responses. An event with a payload reason code also carries reason_words, the reason in the
// caller's language.
func eventOf(ctx context.Context, event room.Event) map[string]any {
	out := map[string]any{"room": event.Room, "seq": event.Seq, "id": event.ID, "kind": event.Kind(), "actor": event.Actor,
		"epoch": event.Epoch, "at": seconds(event.At), "payload": event.Payload}
	var reason string
	switch payload := event.Payload.(type) {
	case room.Failure:
		reason = payload.Reason
	case room.Cancellation:
		reason = payload.Reason
	case room.Deferral:
		reason = payload.Reason
	case room.Activity:
		reason = payload.Reason
	case room.Outage:
		reason = payload.Reason
	}
	if reason != "" {
		out["reason_words"] = server.ReasonWords(ctx, reason)
	}
	return out
}

// Serializes pending room uploads.
func uploadsOf(staged []room.Staged) []map[string]any {
	out := make([]map[string]any, len(staged))
	for i, kept := range staged {
		out[i] = map[string]any{"upload": kept.Upload, "file": kept.File, "uploaded_at": seconds(kept.Uploaded),
			"expires_at": seconds(kept.Expires)}
	}
	return out
}

// Lists rooms ordered by recent update, supporting limit, offset, and disbanded query parameters.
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
		listed[i] = roomOf(r.Context(), state, false)
	}
	api.Write(w, http.StatusOK, map[string]any{"rooms": listed, "more": more})
	return nil
}

// Creates a room from JSON spec (accepting profile strings, peer/profile strings, or full member objects) or returns an existing room by ID.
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
			// Slash syntax denotes a remote peer profile (peer/profile). An empty suffix selects the default profile on the peer.
			if peer, there, remote := strings.Cut(strings.TrimSpace(profile), "/"); remote {
				members[i] = room.Member{Peer: &room.Peer{Name: peer, Profile: there}}
			}
			continue
		}
		if err := json.Unmarshal(raw, &members[i]); err != nil {
			return refused(http.StatusBadRequest, "The %s member must be a profile string or a member object.", strs.Place(i+1))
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
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(r.Context(), state, false), "existed": !fresh})
	return nil
}

// Returns full room state, optionally including disbanded rooms with retained logs.
func (s served) reading(w http.ResponseWriter, r *http.Request, from server.From) error {
	state, err := s.verbs.State(r.Context(), from, r.PathValue("room_id"), api.Flag(r.URL.Query().Get("disbanded"), false))
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(r.Context(), state, true)})
	return nil
}

// Returns room log events with optional after, limit, newest, and disbanded query parameters.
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
		events[i] = eventOf(r.Context(), event)
	}
	api.Write(w, http.StatusOK, map[string]any{"events": events, "cursor": page.Cursor, "latest": page.Latest, "more": page.More,
		"authority": page.Authority, "epoch": page.Epoch})
	return nil
}

// Posts an idempotent user message to a room.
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
	api.Write(w, http.StatusOK, map[string]any{"event": eventOf(r.Context(), event), "existed": replayed})
	return nil
}

// Stops active work in a room, deduplicated by optional stop ID.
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
	api.Write(w, http.StatusOK, map[string]any{"event": eventOf(r.Context(), event), "stopped": stopped, "existed": replayed})
	return nil
}

// Serializes room settings, representing an unset lead member as null.
func settingsOf(settings room.Settings) map[string]any {
	return map[string]any{"purpose": settings.Purpose, "notes": settings.Notes, "routing": settings.Routing,
		"lead": strs.Nullable(settings.Lead)}
}

// Returns room settings or defaults if none have been saved.
func (s served) settling(w http.ResponseWriter, r *http.Request, from server.From) error {
	settings, err := s.verbs.Settings(r.Context(), from, r.PathValue("room_id"))
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"settings": settingsOf(settings)})
	return nil
}

// Updates room settings idempotently. Omitted routing and lead keep their values, while empty purpose and notes clear them.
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
	api.Write(w, http.StatusOK, map[string]any{"settings": settingsOf(saved), "event": eventOf(r.Context(), event),
		"existed": replayed})
	return nil
}

// Replaces room members idempotently against the expected revision while the room is idle.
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
	api.Write(w, http.StatusOK, map[string]any{"room": roomOf(r.Context(), state, false), "existed": replayed})
	return nil
}

// Lists pending room uploads, newest first.
func (s served) staging(w http.ResponseWriter, r *http.Request, from server.From) error {
	staged, err := s.verbs.Uploads(r.Context(), from, r.PathValue("room_id"), false)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"uploads": uploadsOf(staged)})
	return nil
}

// Stores the request body as a file for a later message. The query gives the file name (name), its upload ID (upload) and its claimed
// media type (mime, or the Content-Type header without it). The server checks the file in the same way RoomsService.Upload does.
func (s served) uploading(w http.ResponseWriter, r *http.Request, from server.From) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, room.MaxFileBytes+1))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return refused(http.StatusRequestEntityTooLarge, "A room file can be at most %s. Send a smaller file.",
				strs.Bytes(room.MaxFileBytes))
		}
		return refused(http.StatusBadRequest, "The file could not be read from the request: %s", strs.Full(err.Error()))
	}
	query := r.URL.Query()
	kept, err := s.verbs.Upload(r.Context(), from, room.Upload{Room: r.PathValue("room_id"), ID: query.Get("upload"),
		Name: query.Get("name"), Mime: strs.Filled(query.Get("mime"), r.Header.Get("Content-Type")), Data: data})
	if err != nil {
		return plain(err)
	}
	staged, err := s.verbs.Uploads(r.Context(), from, r.PathValue("room_id"), false)
	if err != nil {
		return plain(err)
	}
	api.Write(w, http.StatusOK, map[string]any{"file": kept, "uploads": uploadsOf(staged)})
	return nil
}

// Deletes an upload that waits for a message.
func (s served) withdrawing(w http.ResponseWriter, r *http.Request, from server.From) error {
	gone, existed, err := s.verbs.Withdraw(r.Context(), from, r.PathValue("room_id"), r.PathValue("upload_id"))
	if err != nil {
		return plain(err)
	}
	staged, err := s.verbs.Uploads(r.Context(), from, r.PathValue("room_id"), false)
	if err != nil {
		return plain(err)
	}
	out := map[string]any{"existed": existed, "file": nil, "uploads": uploadsOf(staged)}
	if existed {
		out["file"] = gone
	}
	api.Write(w, http.StatusOK, out)
	return nil
}

// Lists the files room messages and replies carry, newest first, with before, limit, and disbanded query parameters.
func (s served) filing(w http.ResponseWriter, r *http.Request, from server.From) error {
	query := r.URL.Query()
	before, err := number(query, "before")
	if err != nil {
		return err
	}
	limit, err := number(query, "limit")
	if err != nil {
		return err
	}
	carried, cursor, more, err := s.verbs.Files(r.Context(), from, r.PathValue("room_id"), before, int(limit),
		api.Flag(query.Get("disbanded"), false))
	if err != nil {
		return plain(err)
	}
	files := make([]map[string]any, len(carried))
	for i, file := range carried {
		files[i] = map[string]any{"file": file.File, "seq": file.Seq, "event": file.Event, "actor": file.Actor, "at": seconds(file.At),
			"to": strs.List(file.To)}
	}
	api.Write(w, http.StatusOK, map[string]any{"files": files, "cursor": cursor, "more": more})
	return nil
}

// Returns the bytes of a file a room message carries, with its media type and name in the response headers.
func (s served) downloading(w http.ResponseWriter, r *http.Request, from server.From) error {
	kept, data, err := s.verbs.Download(r.Context(), from, r.PathValue("room_id"), r.PathValue("file_id"))
	if err != nil {
		return plain(err)
	}
	w.Header().Set("Content-Type", kept.Mime)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": kept.Name}); disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	// The status line is out, so a client that left during the body cannot get an error any more.
	_, _ = w.Write(data)
	return nil
}

// Executes a /rooms command string and returns its text output or a Bad Request refusal on invalid syntax.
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
