package api

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanboard "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/server"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Register exposes the shared task board HTTP endpoints backed by the /kanban verbs.
func Register(registry *api.Registry, verbs *server.Verbs) {
	registry.Register(board{verbs: verbs})
}

// board adapts /kanban command verbs to HTTP API route handlers.
type board struct {
	verbs *server.Verbs
}

// taskIDLimit is the longest task ID path parameter accepted, in bytes.
const taskIDLimit = 64

// validTaskID reports whether id is shaped like a task ID path parameter: an ASCII letter or digit followed by up to 63 ASCII letters,
// digits, underscores, or hyphens. A path separator never passes.
func validTaskID(id string) bool {
	if id == "" || len(id) > taskIDLimit {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case (c == '_' || c == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

func (b board) Routes() []api.Route {
	return []api.Route{
		{Name: "kanban_boards", Method: http.MethodGet, Path: "/api/kanban/boards", Handle: b.boards},
		{Name: "kanban_tasks", Method: http.MethodGet, Path: "/api/kanban/tasks", Handle: b.tasks},
		{Name: "kanban_task", Method: http.MethodGet, Path: "/api/kanban/tasks/{task_id}", Handle: b.task},
		{Name: "kanban_create", Method: http.MethodPost, Path: "/api/kanban/tasks", Handle: b.create},
		{Name: "kanban_command", Method: http.MethodPost, Path: "/api/kanban/command", Handle: b.command},
		{Name: "kanban_estimate", Method: http.MethodPost, Path: "/api/kanban/estimate", Handle: b.estimate},
		{Name: "kanban_task_estimate", Method: http.MethodPost, Path: "/api/kanban/tasks/{task_id}/estimate", Handle: b.taskEstimate},
		{Name: "kanban_bulk", Method: http.MethodPost, Path: "/api/kanban/tasks/bulk", Handle: b.bulk},
		{Name: "kanban_workers", Method: http.MethodGet, Path: "/api/kanban/workers/active", Handle: b.verb("workers --json")},
		{Name: "kanban_run", Method: http.MethodGet, Path: "/api/kanban/runs/{run_id}", Handle: b.runVerb("run")},
		{Name: "kanban_run_inspect", Method: http.MethodGet, Path: "/api/kanban/runs/{run_id}/inspect", Handle: b.runVerb("inspect")},
		{Name: "kanban_run_terminate", Method: http.MethodPost, Path: "/api/kanban/runs/{run_id}/terminate", Handle: b.terminate},
		{Name: "kanban_home_channels", Method: http.MethodGet, Path: "/api/kanban/home-channels", Handle: b.homes},
		{Name: "kanban_home_subscribe", Method: http.MethodPost, Path: "/api/kanban/tasks/{task_id}/home-subscribe/{platform}",
			Handle: b.home("home-subscribe")},
		{Name: "kanban_home_unsubscribe", Method: http.MethodDelete, Path: "/api/kanban/tasks/{task_id}/home-subscribe/{platform}",
			Handle: b.home("home-unsubscribe")},
		{Name: "kanban_workflow", Method: http.MethodGet, Path: "/api/kanban/workflow", Handle: b.verb("workflow --json")},
		{Name: "kanban_orchestration", Method: http.MethodGet, Path: "/api/kanban/orchestration", Handle: b.verb("orchestration --json")},
		{Name: "kanban_orchestration_set", Method: http.MethodPut, Path: "/api/kanban/orchestration", Handle: b.orchestrate},
		{Name: "kanban_attachments", Method: http.MethodGet, Path: "/api/kanban/tasks/{task_id}/attachments", Handle: b.attachments},
		{Name: "kanban_attach", Method: http.MethodPost, Path: "/api/kanban/tasks/{task_id}/attachments", Handle: b.upload},
		{Name: "kanban_attachment", Method: http.MethodGet, Path: "/api/kanban/attachments/{attachment_id}", Handle: b.download},
		{Name: "kanban_detach", Method: http.MethodDelete, Path: "/api/kanban/attachments/{attachment_id}", Handle: b.detach},
		{Name: "kanban_events", Method: http.MethodGet, Path: "/api/kanban/events", Handle: b.events},
	}
}

// run executes a /kanban command for the request's profile and target board.
func (b board) run(r *http.Request, cfg *config.Config, slug, line string) (string, error) {
	return b.verbs.Run(r.Context(), server.From{Profile: cfg.Profile()}, strings.TrimSpace(slug), line)
}

// answer executes a /kanban command and returns its text output or a 400 JSON error.
func (b board) answer(w http.ResponseWriter, r *http.Request, cfg *config.Config, slug, line string) error {
	output, err := b.run(r, cfg, slug, line)
	if err != nil {
		refused(w, err.Error())
		return nil
	}
	api.Write(w, http.StatusOK, map[string]any{"output": output})
	return nil
}

// structured executes a /kanban --json command and writes raw JSON or a 400 JSON error.
func (b board) structured(w http.ResponseWriter, r *http.Request, cfg *config.Config, slug, line string) error {
	output, err := b.run(r, cfg, slug, line)
	if err != nil {
		refused(w, err.Error())
		return nil
	}
	// A --json verb answers JSON, but a line that asks for help, such as a create line holding --help, gets the verb's usage in words,
	// which this route cannot return as JSON.
	if !json.Valid([]byte(output)) {
		refused(w, "The /kanban command this route ran answered in words, not JSON, so the route cannot return its answer. A line that "+
			"asks for help answers in words. Send the command to /api/kanban/command to read its answer.")
		return nil
	}
	api.Write(w, http.StatusOK, json.RawMessage(output))
	return nil
}

// refused writes a 400 Bad Request JSON error response.
func refused(w http.ResponseWriter, message string) {
	api.Refuse(w, http.StatusBadRequest, "", message)
}

// boards lists all boards (including archived) with task counts by status.
func (b board) boards(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	return b.structured(w, r, cfg, "", "boards list --all --json")
}

// tasks lists tasks filtered by query parameters, quoting values safely for the /kanban parser.
func (b board) tasks(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	query := r.URL.Query()
	words := []string{"list", "--json"}
	for _, option := range []string{"status", "assignee", "tenant", "project", "session", "sort"} {
		if value := strings.TrimSpace(query.Get(option)); value != "" {
			words = append(words, "--"+option+"="+value)
		}
	}
	for _, flag := range []string{"mine", "archived"} {
		if api.Flag(query.Get(flag), false) {
			words = append(words, "--"+flag)
		}
	}
	return b.structured(w, r, cfg, query.Get("board"), strs.Quote(words...))
}

// task returns full task details, optionally filtered by run outcome.
func (b board) task(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("task_id")
	if !validTaskID(id) {
		refused(w, id+" is not a valid task ID. Check the task list for valid IDs.")
		return nil
	}
	words := []string{"show", "--json"}
	if outcome := strings.TrimSpace(r.URL.Query().Get("outcome")); outcome != "" {
		words = append(words, "--outcome="+outcome)
	}
	return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote(append(words, "--", id)...))
}

// create creates a task from a /kanban create argument line and returns the created task JSON.
func (b board) create(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Board string `json:"board"`
		Line  string `json:"line"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	return b.structured(w, r, cfg, body.Board, "create --json "+body.Line)
}

// command executes an arbitrary /kanban command string and returns its text output.
func (b board) command(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Board string `json:"board"`
		Words string `json:"words"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	return b.answer(w, r, cfg, body.Board, body.Words)
}

// uploadLimit caps an upload request: the attachment limit plus room for the multipart framing.
const uploadLimit = kanbanboard.AttachmentLimit + 1<<20

// verb returns a handler running a fixed /kanban --json command on the board named by the board query parameter.
func (b board) verb(line string) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		return b.structured(w, r, cfg, r.URL.Query().Get("board"), line)
	}
}

// validTask writes a 400 and reports false when the task_id path parameter is not a task ID.
func validTask(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("task_id")
	if !validTaskID(id) {
		refused(w, id+" is not a valid task ID. Check the task list for valid IDs.")
		return "", false
	}
	return id, true
}

// numberOf reads a positive numeric path parameter, writing a 400 when it is not one.
func numberOf(w http.ResponseWriter, r *http.Request, name, noun string) (int64, bool) {
	value, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || value < 1 {
		refused(w, r.PathValue(name)+" is not a valid "+noun+" ID.")
		return 0, false
	}
	return value, true
}

// runVerb returns a handler running a run verb on the run_id path parameter.
func (b board) runVerb(name string) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		id, ok := numberOf(w, r, "run_id", "run")
		if !ok {
			return nil
		}
		return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote(name, "--json", "--", strconv.FormatInt(id, 10)))
	}
}

// estimate estimates a task from a title and body before it exists.
func (b board) estimate(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Board string `json:"board"`
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	return b.structured(w, r, cfg, body.Board, strs.Quote("estimate", "--json", "--title="+body.Title, "--body="+body.Body))
}

// taskEstimate estimates an existing task.
func (b board) taskEstimate(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id, ok := validTask(w, r)
	if !ok {
		return nil
	}
	return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote("estimate", "--json", "--", id))
}

// terminate stops a run's worker.
func (b board) terminate(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id, ok := numberOf(w, r, "run_id", "run")
	if !ok {
		return nil
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := api.Optional(w, r, &body); err != nil {
		return err
	}
	return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote("terminate", "--json", "--reason="+body.Reason, "--",
		strconv.FormatInt(id, 10)))
}

// bulk applies one change to many tasks.
func (b board) bulk(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Board       string         `json:"board"`
		IDs         []string       `json:"ids"`
		Status      *string        `json:"status"`
		Assignee    *string        `json:"assignee"`
		Priority    *int           `json:"priority"`
		Archive     bool           `json:"archive"`
		Result      *string        `json:"result"`
		Summary     *string        `json:"summary"`
		Metadata    map[string]any `json:"metadata"`
		Reclaim     bool           `json:"reclaim_first"`
		Model       *string        `json:"model_override"`
		Provider    *string        `json:"provider_override"`
		ClearModel  bool           `json:"clear_model_override"`
		Effort      *string        `json:"reasoning_effort"`
		ClearEffort bool           `json:"clear_reasoning_effort"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	var ids []string
	for _, id := range body.IDs {
		if id = strings.TrimSpace(id); id != "" {
			if !validTaskID(id) {
				refused(w, id+" is not a valid task ID.")
				return nil
			}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		refused(w, "ids is required.")
		return nil
	}
	words := []string{"bulk", "--json", "--ids=" + strings.Join(ids, ",")}
	text := func(flag string, value *string) {
		if value != nil {
			words = append(words, "--"+flag+"="+*value)
		}
	}
	text("status", body.Status)
	text("assignee", body.Assignee)
	text("result", body.Result)
	text("summary", body.Summary)
	if body.Priority != nil {
		words = append(words, "--priority="+strconv.Itoa(*body.Priority))
	}
	if body.Metadata != nil {
		data, _ := json.Marshal(body.Metadata)
		words = append(words, "--metadata="+string(data))
	}
	if body.Archive {
		words = append(words, "--archive")
	}
	if body.Reclaim {
		words = append(words, "--reclaim")
	}
	switch {
	case body.ClearModel:
		words = append(words, "--model=none")
	case body.Model != nil:
		words = append(words, "--model="+*body.Model)
	}
	text("provider", body.Provider)
	switch {
	case body.ClearEffort:
		words = append(words, "--effort=")
	case body.Effort != nil:
		words = append(words, "--effort="+*body.Effort)
	}
	return b.structured(w, r, cfg, body.Board, strs.Quote(words...))
}

// homes lists home channels and, for a task_id query, whether the task notifies each.
func (b board) homes(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	words := []string{"home-channels", "--json"}
	if id := strings.TrimSpace(r.URL.Query().Get("task_id")); id != "" {
		if !validTaskID(id) {
			refused(w, id+" is not a valid task ID.")
			return nil
		}
		words = append(words, "--", id)
	}
	return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote(words...))
}

// home returns a handler subscribing or unsubscribing a task to a chat app's home channel.
func (b board) home(verb string) api.Handler {
	return func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
		id, ok := validTask(w, r)
		if !ok {
			return nil
		}
		return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote(verb, "--json", "--", id, r.PathValue("platform")))
	}
}

// orchestrate updates the board's orchestration settings. Only the fields given change, and a blank profile clears it.
func (b board) orchestrate(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Planner   *string `json:"orchestrator_profile"`
		Assignee  *string `json:"default_assignee"`
		Decompose *bool   `json:"auto_decompose"`
		Promote   *bool   `json:"auto_promote_children"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	words := []string{"orchestration", "--json"}
	if body.Planner != nil {
		words = append(words, "--planner="+*body.Planner)
	}
	if body.Assignee != nil {
		words = append(words, "--default-assignee="+*body.Assignee)
	}
	if body.Decompose != nil {
		words = append(words, "--auto-decompose="+strconv.FormatBool(*body.Decompose))
	}
	if body.Promote != nil {
		words = append(words, "--auto-promote="+strconv.FormatBool(*body.Promote))
	}
	return b.structured(w, r, cfg, "", strs.Quote(words...))
}

// attachments lists a task's attachments.
func (b board) attachments(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id, ok := validTask(w, r)
	if !ok {
		return nil
	}
	return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote("attachments", "--json", "--", id))
}

// upload stores a multipart file upload (field "file") as a task attachment.
func (b board) upload(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id, ok := validTask(w, r)
	if !ok {
		return nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, uploadLimit)
	file, header, err := r.FormFile("file")
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		api.Refuse(w, http.StatusRequestEntityTooLarge, "", kanbanboard.ErrTooLarge.Error())
		return nil
	}
	if err != nil {
		refused(w, "Send the file as multipart form data in a field named file, up to "+strs.Size(kanbanboard.AttachmentLimit)+".")
		return nil
	}
	defer file.Close()
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	kind := strings.TrimSpace(header.Header.Get("Content-Type"))
	kept, err := b.verbs.Upload(r.Context(), server.From{Profile: cfg.Profile()}, r.URL.Query().Get("board"), id, header.Filename, kind, file)
	switch {
	case errors.Is(err, kanbanboard.ErrTooLarge):
		api.Refuse(w, http.StatusRequestEntityTooLarge, "", err.Error())
		return nil
	case err != nil:
		refused(w, err.Error())
		return nil
	}
	api.Write(w, http.StatusOK, map[string]any{"ok": true, "attachment": map[string]any{"id": kept.ID, "task_id": kept.Task,
		"filename": kept.Name, "content_type": kept.Type, "size": kept.Size, "uploaded_by": kept.By, "created_at": kept.At.Unix()}})
	return nil
}

// download streams an attachment's stored file.
func (b board) download(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id, ok := numberOf(w, r, "attachment_id", "attachment")
	if !ok {
		return nil
	}
	kept, err := b.verbs.Download(r.Context(), r.URL.Query().Get("board"), id)
	if err != nil {
		api.Refuse(w, http.StatusNotFound, "", err.Error())
		return nil
	}
	file, err := os.Open(kept.Path)
	if err != nil {
		api.Refuse(w, http.StatusNotFound, "", "The attachment file is missing from the board folder.")
		return nil
	}
	defer file.Close()
	if kept.Type != "" {
		w.Header().Set("Content-Type", kept.Type)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": kept.Name}))
	http.ServeContent(w, r, kept.Name, kept.At, file)
	return nil
}

// detach removes an attachment.
func (b board) detach(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id, ok := numberOf(w, r, "attachment_id", "attachment")
	if !ok {
		return nil
	}
	return b.answer(w, r, cfg, r.URL.Query().Get("board"), strs.Quote("detach", strconv.FormatInt(id, 10)))
}

// events streams board events as Server-Sent Events, as KanbanService.WatchEvents does: each batch is one "events" message carrying the
// events, the cursor to resume from, the board's event history, and missed when the events after the cursor resumed from could not all
// be sent. Query parameters: board, task, assignee, tenant, kinds (comma-separated), after (cursor), recent (send the newest page first),
// resume (after is a cursor the stream sent) and history (the history that cursor counts in).
func (b board) events(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	query := r.URL.Query()
	asked := kanbanboard.EventQuery{Task: strings.TrimSpace(query.Get("task")), Assignee: strings.TrimSpace(query.Get("assignee")),
		Tenant: strings.TrimSpace(query.Get("tenant"))}
	kinds, err := kanbanboard.KindsOf(strings.Split(query.Get("kinds"), ","))
	if err != nil {
		refused(w, err.Error())
		return nil
	}
	asked.Kinds = kinds
	if after := strings.TrimSpace(query.Get("after")); after != "" {
		value, err := strconv.ParseInt(after, 10, 64)
		if err != nil || value < 0 {
			refused(w, "after must be an event cursor, a number of zero or more.")
			return nil
		}
		asked.After = value
	}
	// resume says the cursor is one the stream sent, which the events after it follow also when it is 0.
	asked.Onward = api.Flag(query.Get("resume"), false)
	if _, ok := w.(http.Flusher); !ok {
		refused(w, "This connection cannot stream events.")
		return nil
	}
	// The stream has the API's stream headers and keepalive comments, so a client or proxy keeps it open while the board is quiet.
	api.Feed(w, r, func(ctx context.Context, send func(name string, data any) bool) {
		err := b.verbs.Follow(ctx, query.Get("board"), asked, api.Flag(query.Get("recent"), false), strings.TrimSpace(query.Get("history")),
			func(batch server.Batch) error {
				rows := make([]map[string]any, len(batch.Events))
				for i, event := range batch.Events {
					rows[i] = map[string]any{"id": event.ID, "task_id": event.Task, "title": event.Title, "kind": event.Kind,
						"payload": event.Payload, "assignee": event.Assignee, "run_id": event.Run, "created_at": event.At.Unix()}
				}
				data, err := json.Marshal(map[string]any{"events": rows, "cursor": batch.Cursor, "history": batch.History,
					"missed": batch.Missed})
				if err != nil {
					return err
				}
				if !send("events", data) {
					return ctx.Err()
				}
				return nil
			})
		if err != nil && ctx.Err() == nil {
			// The error event carries the failure as a JSON string, with secrets masked like the API's error answers.
			said, _ := json.Marshal(redact.Logged(err.Error()))
			send("error", said)
		}
	})
	return nil
}
