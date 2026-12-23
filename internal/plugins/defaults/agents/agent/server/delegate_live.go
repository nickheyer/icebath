package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// liveRetention is how long delegation live transcripts are kept unless a stored subagent session still references them.
	liveRetention = 7 * 24 * time.Hour
	// liveResultMax caps tool result lines in the live transcript (the full result stays in the subagent session).
	liveResultMax = 400
	// liveStreamFlush is the streamed reply buffer size in bytes before flushing a transcript line.
	liveStreamFlush = 4000
	liveTimeFormat  = "2006-01-02 15:04:05"
)

// liveRoot returns the directory storing live transcripts for the active profile's delegations.
func liveRoot(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "delegation", "live")
}

// transcript is an append-only activity log for a running subagent, where the first write failure disables further writes.
type transcript struct {
	path string
	mu   sync.Mutex
	ok   bool
	// Unflushed streamed reply text.
	stream strings.Builder
}

// clipped formats text onto a single line truncated to limit runes, appending the omitted character count.
func clipped(text string, limit int) string {
	text = strs.Line(text)
	if n := utf8.RuneCountInString(text); n > limit {
		text = strs.Head(text, limit) + fmt.Sprintf(" ...(+%d chars)", n-limit)
	}
	return text
}

// newTranscript creates a task transcript file and writes its header and kickoff line, returning an inactive transcript on error.
func newTranscript(cfg *config.Config, delegation string, index int, goal, brief string) *transcript {
	t := &transcript{}
	dir := filepath.Join(liveRoot(cfg), delegation)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Debug().Msgf("Live transcript init (%s task %d) failed: %s", delegation, index, err)
		return t
	}
	path := filepath.Join(dir, fmt.Sprintf("task-%d.log", index))
	goalLine := strs.Line(goal)
	header := "=== icebath subagent live transcript ===\n" +
		fmt.Sprintf("delegation: %s   task: %d\n", delegation, index) +
		fmt.Sprintf("goal: %s\n", childText(cfg, goalLine, true)) +
		fmt.Sprintf("started: %s\n", time.Now().Format(liveTimeFormat)) +
		"(append-only, streams while the subagent runs, so tail -f me)\n" + strings.Repeat("=", 40) + "\n"
	if err := logs.Note(path, header); err != nil {
		log.Debug().Msgf("Live transcript init (%s task %d) failed: %s", delegation, index, err)
		return t
	}
	t.path, t.ok = path, true
	kickoff := "kickoff: " + goalLine
	if strings.TrimSpace(brief) != "" {
		kickoff += " | context: " + strs.Line(brief)
	}
	t.event(cfg, "user", kickoff)
	return t
}

// event appends one timestamped, secret-redacted line for role to the transcript.
func (t *transcript) event(cfg *config.Config, role, text string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.ok {
		return
	}
	line := fmt.Sprintf("%s %-9s| %s\n", time.Now().Format("15:04:05"), role, childText(cfg, text, true))
	file := logs.File(cfg, t.path)
	_, err := file.Write([]byte(line))
	file.Close()
	if err != nil {
		t.ok = false
		log.Debug().Msgf("Live transcript write failed (%s): %s", t.path, err)
	}
}

// line appends non-empty text as a single line under role.
func (t *transcript) line(cfg *config.Config, role, text string) {
	if text = strs.Line(text); text != "" {
		t.event(cfg, role, text)
	}
}

// streamed buffers delta text and flushes it as an assistant line once liveStreamFlush is reached.
func (t *transcript) streamed(cfg *config.Config, delta string) {
	if t == nil || delta == "" {
		return
	}
	t.mu.Lock()
	t.stream.WriteString(delta)
	full := t.stream.Len() >= liveStreamFlush
	t.mu.Unlock()
	if full {
		t.flush(cfg)
	}
}

func (t *transcript) flush(cfg *config.Config) {
	if t == nil {
		return
	}
	t.mu.Lock()
	text := t.stream.String()
	t.stream.Reset()
	t.mu.Unlock()
	t.line(cfg, "assistant", text)
}

func (t *transcript) thinking(cfg *config.Config, text string) {
	t.line(cfg, "think", text)
}

func (t *transcript) toolStart(cfg *config.Config, name, args string) {
	t.flush(cfg)
	t.event(cfg, "tool", fmt.Sprintf("-> %s(%s)", cmp.Or(name, "?"), strs.Line(args)))
}

func (t *transcript) toolResult(cfg *config.Config, name, result string, took time.Duration, failed bool) {
	status := "ok"
	if failed {
		status = "ERROR"
	}
	t.event(cfg, "result", fmt.Sprintf("%s %s %ss: %s", cmp.Or(name, "?"), status, strconv.FormatFloat(took.Seconds(), 'f', 1, 64),
		clipped(result, liveResultMax)))
}

func (t *transcript) marker(cfg *config.Config, text string) {
	t.flush(cfg)
	t.event(cfg, "final", strs.Line(text))
}

func (t *transcript) started(cfg *config.Config, goal string) {
	t.event(cfg, "start", strs.Line(goal))
}

// completed writes the final status, duration, and optional summary to the transcript.
func (t *transcript) completed(cfg *config.Config, status string, duration float64, summary string) {
	parts := []string{"status=" + cmp.Or(status, "?"), fmt.Sprintf("duration=%ss", strconv.FormatFloat(duration, 'f', -1, 64))}
	if summary != "" {
		parts = append(parts, "summary: "+strs.Line(summary))
	}
	t.marker(cfg, strings.Join(parts, " "))
}

// finalize appends the terminal status, exit reason, and error to the transcript.
func (t *transcript) finalize(cfg *config.Config, e *entry) {
	parts := []string{"end status=" + cmp.Or(e.Status, "?")}
	if e.ExitReason != "" {
		parts = append(parts, "exit_reason="+e.ExitReason)
	}
	if e.ExitReason == "max_iterations" {
		parts = append(parts, "(iteration budget exhausted)")
	}
	if e.Error != "" {
		parts = append(parts, "error: "+strs.Line(e.Error))
	}
	t.marker(cfg, strings.Join(parts, " "))
}

// manifest records metadata, task goals, log paths, and statuses for a delegation.
type manifest struct {
	Delegation string         `json:"delegation_id"`
	Started    string         `json:"started"`
	Completed  string         `json:"completed,omitempty"`
	Tasks      int            `json:"task_count"`
	Model      string         `json:"model,omitempty"`
	Provider   string         `json:"provider,omitempty"`
	Entries    []manifestTask `json:"tasks"`
}

type manifestTask struct {
	Index      int    `json:"index"`
	Goal       string `json:"goal"`
	Log        string `json:"log,omitempty"`
	Status     string `json:"status"`
	ExitReason string `json:"exit_reason,omitempty"`
	Model      string `json:"model,omitempty"`
}

// transcripts prunes expired delegation directories and creates live transcripts and a manifest for tasks, returning the delegation ID and writers.
func (a *Agent) transcripts(ctx context.Context, cfg *config.Config, tasks []*task, model, provider string) (string, []*transcript) {
	a.pruneLive(ctx, cfg)
	id := "deleg_" + strs.Random(4)
	writers := make([]*transcript, len(tasks))
	made := false
	for i, t := range tasks {
		writers[i] = newTranscript(cfg, id, i, t.goal, t.context)
		made = made || writers[i].path != ""
	}
	if !made {
		return "", writers
	}
	m := manifest{Delegation: id, Started: time.Now().Format(liveTimeFormat), Tasks: len(tasks), Model: model, Provider: provider}
	for i, t := range tasks {
		m.Entries = append(m.Entries, manifestTask{Index: i, Goal: childText(cfg, t.goal, true), Log: writers[i].path, Status: "running"})
	}
	writeManifest(cfg, m)
	return id, writers
}

func manifestPath(cfg *config.Config, delegation string) string {
	return filepath.Join(liveRoot(cfg), delegation, "manifest.json")
}

func writeManifest(cfg *config.Config, m manifest) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err == nil {
		err = fsx.Write(manifestPath(cfg, m.Delegation), data, 0o600)
	}
	if err != nil {
		log.Debug().Msg("Live transcript manifest write failed: " + err.Error())
	}
}

// updateManifest updates task statuses in manifest.json and stamps completion time when completed is true.
func updateManifest(cfg *config.Config, delegation string, results []*entry, completed bool) {
	if delegation == "" {
		return
	}
	data, err := os.ReadFile(manifestPath(cfg, delegation))
	if err != nil {
		log.Debug().Msg("Live transcript manifest update failed: " + err.Error())
		return
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		log.Debug().Msg("Live transcript manifest update failed: " + err.Error())
		return
	}
	for _, e := range results {
		for i := range m.Entries {
			if m.Entries[i].Index != e.TaskIndex {
				continue
			}
			m.Entries[i].Status = cmp.Or(e.Status, m.Entries[i].Status)
			if e.ExitReason != "" {
				m.Entries[i].ExitReason = e.ExitReason
			}
			if e.Model != "" {
				m.Entries[i].Model = e.Model
			}
		}
	}
	if m.Model == "" {
		for _, t := range m.Entries {
			if t.Model != "" {
				m.Model = t.Model
				break
			}
		}
	}
	if completed {
		m.Completed = time.Now().Format(liveTimeFormat)
	}
	writeManifest(cfg, m)
}

// pruneLive removes delegation directories older than liveRetention that no stored subagent session references.
func (a *Agent) pruneLive(ctx context.Context, cfg *config.Config) {
	root := liveRoot(cfg)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-liveRetention)
	var kept map[string]bool
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !info.ModTime().Before(cutoff) {
			continue
		}
		if kept == nil {
			if kept, err = a.namedTranscripts(ctx); err != nil {
				return
			}
		}
		if kept[dir] {
			continue
		}
		os.RemoveAll(dir)
	}
}

// namedTranscripts returns the set of transcript directories referenced by stored subagent sessions.
func (a *Agent) namedTranscripts(ctx context.Context) (map[string]bool, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	children, _, err := sessions.ListBare(ctx, store, subagentFilter())
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range children {
		if path := delegatedOf(s).transcript; path != "" {
			out[filepath.Dir(path)] = true
		}
	}
	return out, nil
}
