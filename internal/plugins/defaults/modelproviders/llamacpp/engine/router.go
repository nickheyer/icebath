package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// local is the client for the server on this computer. It never goes through a proxy, and it refuses every redirect, so the server key
// never leaves the server address and a redirect answer reaches the caller like any other status
var local = &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8, DialContext: httpx.Dial},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// textShare is the share of the load progress for the text model stage. The projector and draft stages split the rest
const textShare = 0.85

// resident has the status that the server's model list reports for a model loaded in memory. The unloaded and loading statuses are
// checked where they matter, and a server that icebath starts never puts models to sleep and never downloads models on its own.
var resident = map[string]bool{"loaded": true}

// call sends one request with the server key to the server's own routes, and decodes the JSON answer into the given value. An answer
// outside 2xx returns a ServerError with its status and the server message
func (e *Engine) call(ctx context.Context, r Record, method, path string, body, into any, timeout time.Duration) error {
	key, err := e.key()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, r.Root()+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := local.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return &ServerError{Status: response.StatusCode, Message: message(data)}
	}
	if into == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, into)
}

// ServerError is a server refusal: its status and its message
type ServerError struct {
	Status  int
	Message string
}

func (e *ServerError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("The local model server answered with HTTP status %d.", e.Status)
	}
	return fmt.Sprintf("The local model server answered with HTTP status %d: %s", e.Status, e.Message)
}

// message returns the error message in a server error answer, or the trimmed body when the answer has no error message
func message(data []byte) string {
	var answer struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(data, &answer) == nil {
		switch t := answer.Error.(type) {
		case string:
			return t
		case map[string]any:
			if text, ok := t["message"].(string); ok {
				return text
			}
		}
	}
	return strings.TrimSpace(string(data))
}

// Listed is one model in the server list: its id, its status, and the start flags for the model
type Listed struct {
	ID     string
	Status string
	Args   []string
}

// Listed returns the models in the server list with the status for each model
func (e *Engine) Listed(ctx context.Context, r Record) ([]Listed, error) {
	var answer struct {
		Data []struct {
			ID     string `json:"id"`
			Status struct {
				Value string   `json:"value"`
				Args  []string `json:"args"`
			} `json:"status"`
		} `json:"data"`
	}
	if err := e.call(ctx, r, http.MethodGet, "/models", nil, &answer, 10*time.Second); err != nil {
		return nil, err
	}
	out := make([]Listed, 0, len(answer.Data))
	for _, m := range answer.Data {
		out = append(out, Listed{ID: m.ID, Status: m.Status.Value, Args: m.Status.Args})
	}
	return out, nil
}

// status returns the status for the model in the list, or an empty string when the list has no model with that id
func status(listed []Listed, model string) string {
	if i := slices.IndexFunc(listed, func(l Listed) bool { return l.ID == model }); i >= 0 {
		return listed[i].Status
	}
	return ""
}

// Progress is the progress for a load: its stage and its share of the whole load in percent
type Progress struct {
	Stage   string
	Percent int
}

// Line returns a line for the user about the model load while a request waits for the model
func (p Progress) Line(model string) string {
	if p.Percent > 0 {
		return fmt.Sprintf("Loading %s into memory: %d%%.", model, p.Percent)
	}
	return fmt.Sprintf("Loading %s into memory.", model)
}

// Loading returns the progress for each model that is loading, for the screens
func (e *Engine) Loading() map[string]Progress {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]Progress, len(e.loading))
	for model, p := range e.loading {
		out[model] = p
	}
	return out
}

// Load loads the model unless the server has it in memory, and reports the load progress from the server event stream through tell until
// the model is loaded. An error explains why the load failed and ends with the server log tail
func (e *Engine) Load(ctx context.Context, r Record, model string, tell func(Progress)) error {
	listed, err := e.Listed(ctx, r)
	if err != nil {
		return fmt.Errorf("The local model server does not answer: %w", err)
	}
	switch got := status(listed, model); {
	case resident[got]:
		return nil
	case got == "":
		if err := e.reload(ctx, r); err != nil {
			return err
		}
		if listed, err = e.Listed(ctx, r); err != nil {
			return err
		}
		if status(listed, model) == "" {
			return fmt.Errorf("The local model server does not list the model %s. It may not fit this computer: see /local.", model)
		}
	}
	since := e.logSize()
	found, _ := e.Model(model)
	build := buildOf(r.Version)
	failed := func(text string) error {
		if refused := e.learnLoad(found, build, since, false); len(refused) > 0 {
			return errors.New(refusedText(refused, r.Version))
		}
		return errors.New(text)
	}
	follow, stop := context.WithCancel(ctx)
	defer stop()
	go e.follow(follow, r, model, tell)
	defer func() {
		e.mu.Lock()
		delete(e.loading, model)
		e.mu.Unlock()
	}()
	if err := e.call(ctx, r, http.MethodPost, "/models/load", map[string]string{"model": model}, nil, time.Minute); err != nil {
		// The server answers status 400 to a load request for a model that is already loading, and another icebath may have asked for
		// that load a moment before
		listed, again := e.Listed(ctx, r)
		if got := status(listed, model); again != nil || !resident[got] && got != "loading" {
			return fmt.Errorf("The local model server did not load %s: %w", model, err)
		}
	}
	for {
		if !r.Live() {
			return failed(fmt.Sprintf("The local model server ended while it loaded %s%s", model, e.tail()))
		}
		listed, err := e.Listed(ctx, r)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		// The server marks a model loading before it answers the request to load it, so a model unloaded since has ended its load
		// without loading, failed or stopped
		switch got := status(listed, model); {
		case resident[got]:
			alone := !slices.ContainsFunc(listed, func(l Listed) bool { return l.ID != model && l.Status == "loading" })
			e.learnLoad(found, build, since, alone)
			return nil
		case got == "unloaded":
			return failed(fmt.Sprintf("The local model server could not load %s%s", model, e.tail()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// follow reads the server model event stream while the model loads, and keeps and reports the load progress
func (e *Engine) follow(ctx context.Context, r Record, model string, tell func(Progress)) {
	key, err := e.key()
	if err != nil {
		return
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Root()+"/models/sse", nil)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Accept", "text/event-stream")
	response, err := local.Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return
	}
	lines := bufio.NewScanner(response.Body)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(strings.TrimSpace(lines.Text()), "data:")
		if !ok {
			continue
		}
		var event struct {
			Model string `json:"model"`
			Data  struct {
				Status   string `json:"status"`
				Progress struct {
					Stages  json.RawMessage `json:"stages"`
					Current string          `json:"current"`
					Value   float64         `json:"value"`
				} `json:"progress"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &event) != nil || event.Model != model || event.Data.Status != "loading" {
			continue
		}
		p := Progress{Stage: event.Data.Progress.Current, Percent: composite(stages(event.Data.Progress.Stages), event.Data.Progress.Current,
			event.Data.Progress.Value)}
		e.mu.Lock()
		e.loading[model] = p
		e.mu.Unlock()
		if tell != nil {
			tell(p)
		}
	}
}

// stages returns the load stage names in order, from a list or from the object keys in document order
func stages(raw json.RawMessage) []string {
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	var keys []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return keys
		}
		if key, ok := token.(string); ok {
			keys = append(keys, key)
		}
		var skip json.RawMessage
		if decoder.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// composite returns the percent of the whole load that the stage and its value make. The text model stage takes most of the load
func composite(stages []string, current string, value float64) int {
	percent := func(x float64) int {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return int(max(0, min(100, math.Round(x*100))))
	}
	if len(stages) < 2 || !slices.Contains(stages, current) {
		return percent(value)
	}
	others := 0
	for _, s := range stages {
		if s != "text_model" {
			others++
		}
	}
	share := 0.0
	if others > 0 {
		share = (1 - textShare) / float64(others)
	}
	offset := 0.0
	for _, s := range stages {
		part := share
		if s == "text_model" {
			part = textShare
		}
		if s == current {
			return percent(offset + part*value)
		}
		offset += part
	}
	return percent(value)
}

// Unload frees the model memory now, then waits a little for the model to leave memory. The server lists the model with its earlier
// status, loaded or loading, until the instance that it asked to stop has ended
func (e *Engine) Unload(ctx context.Context, r Record, model string) error {
	if err := e.call(ctx, r, http.MethodPost, "/models/unload", map[string]string{"model": model}, nil, 2*time.Minute); err != nil {
		return fmt.Errorf("The local model server did not unload %s: %w", model, err)
	}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		listed, err := e.Listed(ctx, r)
		if err != nil {
			return nil
		}
		if got := status(listed, model); got == "" || got == "unloaded" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return nil
}

// reload makes the server read its presets and its folder again. The server unloads each loaded model with changed flags
func (e *Engine) reload(ctx context.Context, r Record) error {
	if err := e.call(ctx, r, http.MethodGet, "/models?reload=1", nil, nil, 30*time.Second); err != nil {
		return fmt.Errorf("The local model server did not read its models again: %w", err)
	}
	return nil
}

// child returns the query that selects one server model without loading it
func child(model string) string {
	return "model=" + url.QueryEscape(model) + "&autoload=false"
}

// Idle reports whether the model has no active request. A refusal with status 400 counts the model as idle, and any other failure
// returns false with the error
func (e *Engine) Idle(ctx context.Context, r Record, model string) (bool, error) {
	var slots []struct {
		Processing bool `json:"is_processing"`
	}
	if err := e.call(ctx, r, http.MethodGet, "/slots?"+child(model), nil, &slots, 10*time.Second); err != nil {
		var refused *ServerError
		if errors.As(err, &refused) && refused.Status == http.StatusBadRequest {
			return true, nil
		}
		return false, err
	}
	for _, slot := range slots {
		if slot.Processing {
			return false, nil
		}
	}
	return true, nil
}

// Granted returns the context window that the server gave a loaded model, or 0 when the answer has no window
func (e *Engine) Granted(ctx context.Context, r Record, model string) int {
	var props struct {
		Settings struct {
			Context int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if e.call(ctx, r, http.MethodGet, "/props?"+child(model), nil, &props, 5*time.Second) != nil {
		return 0
	}
	return props.Settings.Context
}

// touch records when this process last sent the model a request, for the idle unload that every icebath in the settings folder reads
func (e *Engine) touch(model string) {
	e.mu.Lock()
	last := e.used[model]
	now := time.Now()
	e.used[model] = now
	e.mu.Unlock()
	if now.Sub(last) < 10*time.Second {
		return
	}
	path := filepath.Join(e.Dir(), "used.json")
	unlock, err := fsx.Lock(context.Background(), path+".lock", 2*time.Second)
	if err != nil {
		return
	}
	defer unlock()
	all := map[string]time.Time{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &all)
	}
	all[model] = now
	data, err := json.Marshal(all)
	if err == nil {
		err = fsx.Write(path, data, 0o644)
	}
	if err != nil {
		log.Warn().Err(err).Str("model", model).Msg("When a local model was last asked could not be kept")
	}
}

// Used returns when any icebath in the settings folder last sent each model a request
func (e *Engine) Used() map[string]time.Time {
	all := map[string]time.Time{}
	if data, err := os.ReadFile(filepath.Join(e.Dir(), "used.json")); err == nil {
		_ = json.Unmarshal(data, &all)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for model, at := range e.used {
		if at.After(all[model]) {
			all[model] = at
		}
	}
	return all
}

// metric returns the value that the server metrics give for the named metric and model, or 0 when the answer is not a success or has
// no such value
func (e *Engine) metric(ctx context.Context, r Record, model, name string) float64 {
	key, err := e.key()
	if err != nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Root()+"/metrics?"+child(model), nil)
	if err != nil {
		return 0
	}
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := local.Do(request)
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0
	}
	lines := bufio.NewScanner(response.Body)
	for lines.Scan() {
		if line := lines.Text(); strings.HasPrefix(line, name+" ") || strings.HasPrefix(line, name+"{") {
			fields := strings.Fields(line)
			n, _ := strconv.ParseFloat(fields[len(fields)-1], 64)
			return n
		}
	}
	return 0
}
