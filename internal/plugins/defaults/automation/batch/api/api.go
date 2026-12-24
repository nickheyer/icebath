package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Register exposes batch HTTP API endpoints to list, start, inspect, stop, continue, or remove batches, and run /batch commands.
func Register(registry *api.Registry, batches *server.Batches, verbs *server.Verbs) {
	registry.Register(routes{batches: batches, verbs: verbs})
}

type routes struct {
	batches *server.Batches
	verbs   *server.Verbs
}

func (h routes) Routes() []api.Route {
	return []api.Route{
		{Name: "batch_list", Method: http.MethodGet, Path: "/api/batches", Handle: h.list},
		{Name: "batch_start", Method: http.MethodPost, Path: "/api/batches", Handle: h.start},
		{Name: "batch_show", Method: http.MethodGet, Path: "/api/batches/{name}", Handle: h.show},
		{Name: "batch_rows", Method: http.MethodGet, Path: "/api/batches/{name}/rows", Handle: h.rows},
		{Name: "batch_stop", Method: http.MethodPost, Path: "/api/batches/{name}/stop", Handle: h.stop},
		{Name: "batch_continue", Method: http.MethodPost, Path: "/api/batches/{name}/continue", Handle: h.resume},
		{Name: "batch_remove", Method: http.MethodDelete, Path: "/api/batches/{name}", Handle: h.remove},
		{Name: "batch_command", Method: http.MethodPost, Path: "/api/batch/command", Handle: h.command},
	}
}

// batch represents a batch record with its folder path, active row count, whether it runs in this process and what can be done to it,
// for API responses.
type batch struct {
	*server.Record
	Folder  string   `json:"folder"`
	Running int      `json:"running"`
	Here    bool     `json:"here"`
	Actions []string `json:"actions"`
}

func (h routes) response(cfg *config.Config, record *server.Record) batch {
	here := h.batches.Here(cfg, record.Name)
	return batch{Record: record, Folder: record.Folder, Running: len(h.batches.Running(cfg, record.Name)), Here: here,
		Actions: server.Actions(record, here)}
}

// refused writes an HTTP error response mapped from the server error.
func refused(w http.ResponseWriter, err error) error {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, server.ErrNoBatch):
		status = http.StatusNotFound
	case errors.Is(err, server.ErrDown):
		status = http.StatusServiceUnavailable
	case server.Conflicts(err):
		status = http.StatusConflict
	}
	api.Refuse(w, status, "", err.Error())
	return nil
}

// list returns all batches for the profile, newest first, along with available distributions and defaults.
func (h routes) list(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	out := []batch{}
	for _, record := range h.batches.Records(cfg) {
		out = append(out, h.response(cfg, record))
	}
	api.Write(w, http.StatusOK, map[string]any{"batches": out, "distributions": server.Distributions(cfg), "defaults": server.Defaults(cfg)})
	return nil
}

// start creates and starts a batch for the requested dataset, using profile defaults for omitted fields.
func (h routes) start(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	o := server.Defaults(cfg)
	if err := api.Decode(w, r, &o); err != nil {
		return err
	}
	// started_by and started_in give the chat sender and the chat session a batch started from a chat app answers to (Options.By and
	// Options.Asked), which only /batch run from that chat sets. A batch started over the HTTP API belongs to the profile owner, like a
	// batch BatchService.Start starts, so a request body cannot pin its rows on a chat sender or bind them to a chat session.
	o.By, o.Asked = tools.Author{}, ""
	if strings.TrimSpace(o.Name) == "" {
		o.Name = h.batches.Unused(cfg, strings.TrimSuffix(lastPart(o.Dataset), ".jsonl"))
	}
	record, err := h.batches.Begin(cfg, o)
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusCreated, map[string]any{"batch": h.response(cfg, record)})
	return nil
}

// lastPart returns the final path segment for either slash or backslash separators.
func lastPart(path string) string {
	path = strings.TrimRight(strings.ReplaceAll(path, "\\", "/"), "/")
	return path[strings.LastIndex(path, "/")+1:]
}

// show returns a single batch along with its statistics and recent log lines.
func (h routes) show(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	record, err := h.batches.Record(cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	answer := map[string]any{"batch": h.response(cfg, record), "log": h.batches.Log(cfg, record), "statistics": nil}
	if stats, ok := h.batches.Statistics(cfg, record); ok {
		answer["statistics"] = stats
	}
	api.Write(w, http.StatusOK, answer)
	return nil
}

// rows lists a batch's rows from the requested offset up to limit, optionally filtered by state.
func (h routes) rows(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	query := r.URL.Query()
	offset, _ := strconv.Atoi(query.Get("offset"))
	limit, _ := strconv.Atoi(query.Get("limit"))
	if limit <= 0 {
		limit = 200
	}
	rows, total, err := h.batches.Rows(cfg, r.PathValue("name"), strings.TrimSpace(query.Get("state")), max(offset, 0), limit)
	if err != nil {
		return refused(w, err)
	}
	if rows == nil {
		rows = []server.Row{}
	}
	api.Write(w, http.StatusOK, map[string]any{"rows": rows, "total": total})
	return nil
}

func (h routes) stop(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	msg, err := h.batches.Stop(cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"message": msg})
	return nil
}

func (h routes) resume(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	record, err := h.batches.Continue(cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"batch": h.response(cfg, record)})
	return nil
}

func (h routes) remove(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	msg, err := h.batches.Remove(r.Context(), cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"message": msg})
	return nil
}

// command executes a /batch command string and returns its text output.
func (h routes) command(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body struct {
		Words string `json:"words"`
	}
	if err := api.Decode(w, r, &body); err != nil {
		return err
	}
	output, err := h.verbs.Run(r.Context(), server.From{Config: cfg}, body.Words)
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"output": output})
	return nil
}
