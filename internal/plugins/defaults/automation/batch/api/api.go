package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
)

// Register exposes batches over the HTTP API: list batches, start a batch over a dataset, read a batch with its statistics and rows, stop,
// continue or remove a batch, and run any /batch arguments, answered with the same text as /batch.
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

// A batch as the API answers it: as its folder keeps it, with where its folder is and how many of its rows run now
type batch struct {
	*server.Record
	Folder  string `json:"folder"`
	Running int    `json:"running"`
}

func (h routes) told(cfg *config.Config, record *server.Record) batch {
	return batch{Record: record, Folder: record.Folder, Running: len(h.batches.Running(cfg, record.Name))}
}

// Answers what the request was refused for: 404 for a batch that is not there, 400 for anything else
func refused(w http.ResponseWriter, err error) error {
	status := http.StatusBadRequest
	if errors.Is(err, server.ErrNoBatch) {
		status = http.StatusNotFound
	}
	if errors.Is(err, server.ErrDown) {
		status = http.StatusServiceUnavailable
	}
	api.Write(w, status, map[string]any{"error": err.Error()})
	return nil
}

// Lists the batches of the profile, newest first, with the distributions a batch samples from
func (h routes) list(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	out := []batch{}
	for _, record := range h.batches.Records(cfg) {
		out = append(out, h.told(cfg, record))
	}
	api.Write(w, http.StatusOK, map[string]any{"batches": out, "distributions": server.Distributions(cfg), "defaults": server.Defaults(cfg)})
	return nil
}

// Starts a batch over the dataset the request names, what it leaves out as the settings of the profile say
func (h routes) start(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	o := server.Defaults(cfg)
	if err := api.Decode(w, r, &o); err != nil {
		return err
	}
	if strings.TrimSpace(o.Name) == "" {
		o.Name = h.batches.Unused(cfg, strings.TrimSuffix(lastPart(o.Dataset), ".jsonl"))
	}
	record, err := h.batches.Begin(cfg, o)
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusCreated, map[string]any{"batch": h.told(cfg, record)})
	return nil
}

// Last part of a path written with either separator
func lastPart(path string) string {
	path = strings.TrimRight(strings.ReplaceAll(path, "\\", "/"), "/")
	return path[strings.LastIndex(path, "/")+1:]
}

// Tells one batch, its statistics and the end of its log
func (h routes) show(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	record, err := h.batches.Record(cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	answer := map[string]any{"batch": h.told(cfg, record), "log": h.batches.Log(cfg, record), "statistics": nil}
	if stats, ok := h.batches.Statistics(cfg, record); ok {
		answer["statistics"] = stats
	}
	api.Write(w, http.StatusOK, answer)
	return nil
}

// rows lists a batch's rows from the request's offset, up to its limit, filtered to the requested state when the request gives a state.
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
	said, err := h.batches.Stop(cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"message": said})
	return nil
}

func (h routes) resume(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	record, err := h.batches.Continue(cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"batch": h.told(cfg, record)})
	return nil
}

func (h routes) remove(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	said, err := h.batches.Remove(r.Context(), cfg, r.PathValue("name"))
	if err != nil {
		return refused(w, err)
	}
	api.Write(w, http.StatusOK, map[string]any{"message": said})
	return nil
}

// Runs the words of /batch the request sends, answering their text as output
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
