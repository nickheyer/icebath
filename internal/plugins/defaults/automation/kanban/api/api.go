package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/server"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Register exposes the shared task board HTTP endpoints backed by /kanban commands.
func Register(registry *api.Registry, verbs *server.Verbs) {
	registry.Register(board{verbs: verbs})
}

// board adapts /kanban command verbs to HTTP API route handlers.
type board struct {
	verbs *server.Verbs
}

// taskID matches valid task identifier path parameters.
var taskID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func (b board) Routes() []api.Route {
	return []api.Route{
		{Name: "kanban_boards", Method: http.MethodGet, Path: "/api/kanban/boards", Handle: b.boards},
		{Name: "kanban_tasks", Method: http.MethodGet, Path: "/api/kanban/tasks", Handle: b.tasks},
		{Name: "kanban_task", Method: http.MethodGet, Path: "/api/kanban/tasks/{task_id}", Handle: b.task},
		{Name: "kanban_create", Method: http.MethodPost, Path: "/api/kanban/tasks", Handle: b.create},
		{Name: "kanban_command", Method: http.MethodPost, Path: "/api/kanban/command", Handle: b.command},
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
	api.Write(w, http.StatusOK, json.RawMessage(output))
	return nil
}

// refused writes a 400 Bad Request JSON error response.
func refused(w http.ResponseWriter, message string) {
	api.Write(w, http.StatusBadRequest, map[string]any{"error": message})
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
	if !taskID.MatchString(id) {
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
