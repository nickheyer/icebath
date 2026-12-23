package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// debugging records the calls of the tools named in the profile's debug setting to a JSON log per toolset and session.
type debugging struct {
	// Serializes read-modify-write cycles on the log files.
	mu sync.Mutex
	// Root registry whose toolsets resolve a listed custom or composite toolset to its tools, or nil outside a Tools host.
	host *Registry
}

func (*debugging) Tools() []Def { return nil }

// debugLog is the document a debug log file holds: the session's recorded calls and the span they cover.
type debugLog struct {
	Session string      `json:"session_id"`
	Start   string      `json:"start_time"`
	End     string      `json:"end_time"`
	Enabled bool        `json:"debug_enabled"`
	Total   int         `json:"total_calls"`
	Calls   []debugCall `json:"tool_calls"`
}

// debugCall is one recorded tool call.
type debugCall struct {
	Time       string         `json:"timestamp"`
	Tool       string         `json:"tool_name"`
	Call       string         `json:"tool_call_id,omitempty"`
	Parameters map[string]any `json:"parameters"`
	Error      *string        `json:"error"`
	Size       int            `json:"result_size"`
	Duration   int64          `json:"duration_ms"`
	// Tool-specific facts the handler recorded with Call.Note.
	Details map[string]any `json:"details,omitempty"`
}

// Wrap runs the call and, when its tool or toolset is listed in the debug setting, appends the call to the debug log.
func (d *debugging) Wrap(ctx context.Context, def Def, call *Call, next func(ctx context.Context, args map[string]any) string) string {
	// A hosted agent's calls are its own, so no record of them is kept on this computer.
	if call.Env == nil || call.Env.Config == nil || call.Env.Hosted() || !d.debugged(call.Env.Config, def) {
		return next(ctx, nil)
	}
	started := time.Now()
	result := next(ctx, nil)
	cfg := call.Env.Config
	profile := cfg.Profile()
	parameters := call.Args
	if def.Shown != nil {
		parameters = def.Shown(cfg, call.Args)
	}
	entry := debugCall{Time: started.Format(time.RFC3339Nano), Tool: def.Name, Call: call.ToolCallID, Parameters: scrubbed(profile, parameters),
		Size: len([]rune(result)), Duration: time.Since(started).Milliseconds()}
	if Failed(result) {
		text := redact.Text(profile, ErrorText(result), redact.Mode{})
		entry.Error = &text
	}
	if len(call.notes) > 0 {
		entry.Details = scrubbed(profile, call.notes)
	}
	d.record(cfg, cmp.Or(def.Toolset, def.Name), cmp.Or(call.SessionID, "session"), entry)
	return result
}

// debugged reports whether the profile's debug setting lists def's name, its toolset, or a custom or composite toolset that takes it
// in, the toolsets the setting offers.
func (d *debugging) debugged(cfg *config.Config, def Def) bool {
	listed := cfg.GetStringSlice(toolsconfig.Debug)
	switch {
	case len(listed) == 0:
		return false
	case slices.Contains(listed, def.Name) || def.Toolset != "" && slices.Contains(listed, def.Toolset):
		return true
	case d.host == nil:
		return false
	}
	reached, _ := d.host.root().Sets(cfg).Resolve(listed)
	_, held := reached[def.Name]
	return held
}

// scrubbed returns parameters with secrets redacted from every string value.
func scrubbed(profile string, parameters map[string]any) map[string]any {
	data, err := json.Marshal(parameters)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if json.Unmarshal([]byte(redact.Text(profile, string(data), redact.Mode{})), &out) != nil {
		return map[string]any{}
	}
	return out
}

// record appends entry to the toolset's debug log for session, rewriting the whole document so it always parses.
func (d *debugging) record(cfg *config.Config, toolset, session string, entry debugCall) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs")
	path := filepath.Join(dir, resultFile(toolset+"_debug_"+session, "json"))
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Error().Err(err).Str("toolset", toolset).Msg("tool debug log folder could not be created")
		return
	}
	doc := debugLog{Session: session, Start: entry.Time, Enabled: true}
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &doc) != nil {
			doc = debugLog{Session: session, Start: entry.Time, Enabled: true}
		}
	}
	doc.Calls = append(doc.Calls, entry)
	doc.Total, doc.End = len(doc.Calls), time.Now().Format(time.RFC3339Nano)
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		log.Error().Err(err).Str("toolset", toolset).Msg("tool debug log could not be encoded")
		return
	}
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Error().Err(err).Str("toolset", toolset).Msg("tool debug log could not be saved")
		return
	}
	log.Debug().Str("toolset", toolset).Str("path", path).Msg("tool debug log saved")
}
