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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// local is the HTTP client for the local server. It bypasses proxies and rejects redirects so the API key stays on the server origin.
var local = &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8, DialContext: httpx.Dial},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// textShare is the fraction of load progress assigned to the text model stage.
const textShare = 0.85

// resident reports whether a model status indicates the model is loaded in memory.
func resident(status string) bool { return status == "loaded" }

// call sends an authenticated JSON request to the managed server and decodes any 2xx response into into.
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

// ServerError represents a non-2xx HTTP response from the local model server.
type ServerError struct {
	Status  int
	Message string
}

func (e *ServerError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("Local model server returned HTTP %d.", e.Status)
	}
	return fmt.Sprintf("Local model server returned HTTP %d: %s", e.Status, e.Message)
}

// message extracts an error message from a server JSON error payload or falls back to the trimmed body.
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

// Listed describes a model reported by the server's /models endpoint.
type Listed struct {
	ID     string
	Status string
	Args   []string
}

// Listed queries the managed server for all known models and their load statuses.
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

// status returns the status string for model in listed, or empty if absent.
func status(listed []Listed, model string) string {
	if i := slices.IndexFunc(listed, func(l Listed) bool { return l.ID == model }); i >= 0 {
		return listed[i].Status
	}
	return ""
}

// Progress reports model loading stage and percentage.
type Progress struct {
	Stage   string
	Percent int
}

// Line formats a user-facing progress message for loading model.
func (p Progress) Line(model string) string {
	if p.Percent > 0 {
		return fmt.Sprintf("Loading %s into memory: %d%%.", model, p.Percent)
	}
	return fmt.Sprintf("Loading %s into memory.", model)
}

// Loading returns a snapshot of currently loading models and their progress.
func (e *Engine) Loading() map[string]Progress {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]Progress, len(e.loading))
	for model, p := range e.loading {
		out[model] = p
	}
	return out
}

// Load loads model into server memory if not already resident, streaming progress through tell.
func (e *Engine) Load(ctx context.Context, r Record, model string, tell func(Progress)) error {
	listed, err := e.Listed(ctx, r)
	if err != nil {
		return fmt.Errorf("Local model server did not respond: %w", err)
	}
	switch got := status(listed, model); {
	case resident(got):
		return nil
	case got == "":
		if err := e.reload(ctx, r); err != nil {
			return err
		}
		if listed, err = e.Listed(ctx, r); err != nil {
			return err
		}
		if status(listed, model) == "" {
			return fmt.Errorf("Model %s is not listed by the local server. It may exceed available memory. Run /llamacpp models to see what fits.",
				model)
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
		wake(&e.shifted)
		e.mu.Unlock()
	}()
	if err := e.call(ctx, r, http.MethodPost, "/models/load", map[string]string{"model": model}, nil, time.Minute); err != nil {
		// The server returns HTTP 400 if another process already triggered loading this model.
		listed, again := e.Listed(ctx, r)
		if got := status(listed, model); again != nil || !resident(got) && got != "loading" {
			return fmt.Errorf("Failed to load %s: %w", model, err)
		}
	}
	for {
		if !r.Live() {
			return failed(fmt.Sprintf("Local model server exited while loading %s%s", model, e.tail()))
		}
		listed, err := e.Listed(ctx, r)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		// Status reverts to unloaded if the load failed or was canceled after starting.
		switch got := status(listed, model); {
		case resident(got):
			alone := !slices.ContainsFunc(listed, func(l Listed) bool { return l.ID != model && l.Status == "loading" })
			e.learnLoad(found, build, since, alone)
			return nil
		case got == "unloaded":
			return failed(fmt.Sprintf("Local model server failed to load %s%s", model, e.tail()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// follow subscribes to /models/sse to track loading progress for model.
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
		if e.loading[model] != p {
			e.loading[model] = p
			wake(&e.shifted)
		}
		e.mu.Unlock()
		if tell != nil {
			tell(p)
		}
	}
	// A cancelled watch ends the stream on purpose; anything else means progress stopped arriving before loading finished.
	if err := lines.Err(); err != nil && ctx.Err() == nil {
		log.Debug().Err(err).Str("model", model).Msg("Stopped reading model load progress from llama.cpp")
	}
}

// stages parses loading stage names in order from a JSON array or object.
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

// composite computes overall load percentage across stages, weighting text_model by textShare.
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

// Unload unloads model from server memory and waits for it to finish leaving memory.
func (e *Engine) Unload(ctx context.Context, r Record, model string) error {
	if err := e.call(ctx, r, http.MethodPost, "/models/unload", map[string]string{"model": model}, nil, 2*time.Minute); err != nil {
		return fmt.Errorf("Failed to unload %s: %w", model, err)
	}
	defer e.shift()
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

// reload instructs the server to re-read presets.ini and the models directory.
func (e *Engine) reload(ctx context.Context, r Record) error {
	if err := e.call(ctx, r, http.MethodGet, "/models?reload=1", nil, nil, 30*time.Second); err != nil {
		return fmt.Errorf("Failed to reload server model list: %w", err)
	}
	e.shift()
	return nil
}

// child builds the query string targeting a specific model without autoloading.
func child(model string) string {
	return "model=" + url.QueryEscape(model) + "&autoload=false"
}

// Idle reports whether model has no active inference slots (treating HTTP 400 as idle).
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

// Granted returns the active context window size for a loaded model, or 0 if unavailable.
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

// touch updates the last-used timestamp for model in memory and in used.json.
func (e *Engine) touch(model string) {
	e.mu.Lock()
	last := e.used[model]
	now := time.Now()
	e.used[model] = now
	// The overview shows the last use in whole seconds, so a use in the same second changes nothing it shows.
	if now.Unix() != last.Unix() {
		wake(&e.shifted)
	}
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
		log.Warn().Err(err).Str("model", model).Msg("Failed to save model last-used timestamp")
	}
}

// Used returns the most recent request timestamps for all models across processes.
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

// metric reads a Prometheus counter or gauge for model from /metrics, or returns 0 on failure.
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
	if err := lines.Err(); err != nil {
		log.Debug().Err(err).Str("model", model).Str("metric", name).Msg("Failed to read llama.cpp metrics")
	}
	return 0
}
