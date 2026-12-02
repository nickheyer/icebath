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

// Programs reach the shared task board over the HTTP API: they list the boards and the tasks of one, read a task and add one, each
// answered as the JSON /kanban gives with --json, and run any words of /kanban, answered as the text /kanban answers
func Register(registry *api.Registry, verbs *server.Verbs) {
	registry.Register(board{verbs: verbs})
}

// The words of /kanban as what answers the routes of the board
type board struct {
	verbs *server.Verbs
}

// Ids of tasks as the route of one takes them: the board makes them, so any plain word of letters and digits is one, and nothing that
// could name something else in a path or an option of /kanban is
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

// Runs the words of /kanban on the board the request names, the board in use for none, as the profile the request names: what they
// answered, or an error of what they were refused for
func (b board) run(r *http.Request, cfg *config.Config, slug, line string) (string, error) {
	return b.verbs.Run(r.Context(), server.From{Profile: cfg.Profile()}, strings.TrimSpace(slug), line)
}

// Answers what the words of /kanban answered as output, or what they were refused for as error with 400
func (b board) answer(w http.ResponseWriter, r *http.Request, cfg *config.Config, slug, line string) error {
	output, err := b.run(r, cfg, slug, line)
	if err != nil {
		refused(w, err.Error())
		return nil
	}
	api.Write(w, http.StatusOK, map[string]any{"output": output})
	return nil
}

// Answers with the JSON the words of /kanban gave, as they ask for it with --json, as the body itself; or with what they were refused for
// as error with 400
func (b board) structured(w http.ResponseWriter, r *http.Request, cfg *config.Config, slug, line string) error {
	output, err := b.run(r, cfg, slug, line)
	if err != nil {
		refused(w, err.Error())
		return nil
	}
	api.Write(w, http.StatusOK, json.RawMessage(output))
	return nil
}

// Answers what the request was refused for, with 400
func refused(w http.ResponseWriter, message string) {
	api.Write(w, http.StatusBadRequest, map[string]any{"error": message})
}

// Lists every board of this computer, the archived ones too, each with its tasks by status
func (b board) boards(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	return b.structured(w, r, cfg, "", "boards list --all --json")
}

// Lists the tasks of the board, of the status, the profile, the tenant, the project and the session the request names, in the order it
// names, the request's own profile's for mine, and the archived ones too when it asks; each value given whole to its option, so none reads
// as another option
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

// Tells one task whole, its runs of the outcome the request names alone when it names one
func (b board) task(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("task_id")
	if !taskID.MatchString(id) {
		refused(w, id+" is no id of a task. The id of each task is in the list of the tasks.")
		return nil
	}
	words := []string{"show", "--json"}
	if outcome := strings.TrimSpace(r.URL.Query().Get("outcome")); outcome != "" {
		words = append(words, "--outcome="+outcome)
	}
	return b.structured(w, r, cfg, r.URL.Query().Get("board"), strs.Quote(append(words, "--", id)...))
}

// Adds a task of what follows /kanban create in the line the request sends, such as its --project, answering the task made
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

// Runs the words of /kanban the request sends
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
