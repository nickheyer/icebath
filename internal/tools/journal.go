package tools

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Record of the calls of a family of tools this run, one for each profile, written whole to a JSON file in that profile's logs folder after
// each call while the family's debug setting is on, so no profile's file holds the calls of another
type Journal struct {
	// Family the file is named for, such as image_tools
	Name string
	mu   sync.Mutex
	// Record of this run by the logs folder of its profile
	runs map[string]*journalRun
}

// Calls of one profile this run, under the id its file is named by
type journalRun struct {
	id, start string
	calls     []map[string]any
}

func stamp() string {
	return time.Now().Format("2006-01-02T15:04:05.000000")
}

// Adds a call of the tool to the record of the profile and writes that record again, when the setting under key is on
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
