package tools

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Journal records per-profile debug logs of tool calls to JSON files in each profile's logs directory while debug is enabled.
type Journal struct {
	// Filename prefix for the tool family (e.g., "image_tools").
	Name string
	mu   sync.Mutex
	// Per-profile log state keyed by logs directory path.
	runs map[string]*journalRun
}

// journalRun tracks accumulated tool calls for one profile run.
type journalRun struct {
	id, start string
	calls     []map[string]any
}

func stamp() string {
	return time.Now().Format("2006-01-02T15:04:05.000000")
}

// Record appends a tool call entry to the profile's debug log and rewrites the JSON file if the boolean setting key is enabled.
func (j *Journal) Record(cfg *config.Config, key, tool string, data map[string]any) {
	if !cfg.GetBool(key) {
		return
	}
	call := maps.Clone(data)
	if call == nil {
		call = map[string]any{}
	}
	call["timestamp"], call["tool_name"] = stamp(), tool
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs")
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runs == nil {
		j.runs = map[string]*journalRun{}
	}
	run := j.runs[dir]
	if run == nil {
		run = &journalRun{id: uuid.NewString(), start: stamp()}
		j.runs[dir] = run
	}
	run.calls = append(run.calls, call)
	record, err := json.MarshalIndent(map[string]any{"session_id": run.id, "start_time": run.start, "end_time": stamp(), "debug_enabled": true,
		"total_calls": len(run.calls), "tool_calls": run.calls}, "", "  ")
	if err != nil {
		return
	}
	fsx.Write(filepath.Join(dir, j.Name+"_debug_"+run.id+".json"), record, 0o600)
}
