package server

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// toolStat records call, success, and failure counts for a single tool.
type toolStat struct{ count, success, failure int }

// toolStats tracks per-tool call statistics in first-seen order.
type toolStats struct {
	names  []string
	byTool map[string]*toolStat
}

func newToolStats() *toolStats { return &toolStats{byTool: map[string]*toolStat{}} }

// of returns or initializes the toolStat entry for name.
func (t *toolStats) of(name string) *toolStat {
	stat, ok := t.byTool[name]
	if !ok {
		stat = &toolStat{}
		t.byTool[name] = stat
		t.names = append(t.names, name)
	}
	return stat
}

// merge adds counts from other into t.
func (t *toolStats) merge(other *toolStats) {
	if other == nil {
		return
	}
	for _, name := range other.names {
		from, into := other.byTool[name], t.of(name)
		into.count += from.count
		into.success += from.success
		into.failure += from.failure
	}
}

// calls returns the total number of tool calls across all tools.
func (t *toolStats) calls() int {
	total := 0
	for _, stat := range t.byTool {
		total += stat.count
	}
	return total
}

// reasoningStats tracks assistant replies with and without reasoning content.
type reasoningStats struct{ total, with, without int }

func (r *reasoningStats) merge(other reasoningStats) {
	r.total += other.total
	r.with += other.with
	r.without += other.without
}

// object serializes reasoningStats for statistics.json.
func (r reasoningStats) object() *jsonx.Object {
	return jsonx.NewObject("total_assistant_turns", r.total, "turns_with_reasoning", r.with, "turns_without_reasoning", r.without)
}

// succeeded judges whether a tool result string indicates success.
func succeeded(text string) bool {
	decoded, err := jsonx.Decode([]byte(text))
	if err != nil {
		return text != "" && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), "error:")
	}
	object, ok := decoded.(*jsonx.Object)
	if !ok {
		return true
	}
	if object.Value("error") != nil {
		return false
	}
	if inner, ok := object.Value("content").(*jsonx.Object); ok && inner.Value("error") != nil {
		return false
	}
	return object.Value("success") != false
}

// toolsOf aggregates call and success/failure counts for each tool across messages.
func toolsOf(messages []*sessionsv1.Message) *toolStats {
	stats := newToolStats()
	names := map[string]string{}
	for _, m := range messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			for _, call := range m.GetToolCalls() {
				name := call.GetName()
				if name == "" {
					name = "unknown"
				}
				stats.of(name).count++
				names[call.GetId()] = name
			}
		case sessionsv1.Role_ROLE_TOOL:
			name, known := names[m.GetToolCallId()]
			if !known {
				continue
			}
			text := m.GetSent()
			if text == "" {
				text = m.GetText()
			}
			if !m.GetFailed() && succeeded(text) {
				stats.byTool[name].success++
			} else {
				stats.byTool[name].failure++
			}
		}
	}
	return stats
}

// reasoningOf counts assistant replies with scratchpad or native reasoning and reports whether any included reasoning.
func reasoningOf(messages []*sessionsv1.Message) (reasoningStats, bool) {
	var stats reasoningStats
	for _, m := range messages {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		stats.total++
		if strings.Contains(m.GetText(), "<REASONING_SCRATCHPAD>") || strings.TrimSpace(m.GetReasoning()) != "" {
			stats.with++
		}
	}
	stats.without = stats.total - stats.with
	return stats, stats.with > 0
}

// object serializes toolStat counts for row output.
func (s *toolStat) object() *jsonx.Object {
	return jsonx.NewObject("count", s.count, "success", s.success, "failure", s.failure)
}

// normalized builds a tool_stats object with entries for every known tool so all rows share a consistent schema.
func normalized(stats *toolStats, all []string) *jsonx.Object {
	out := jsonx.NewObject()
	for _, name := range all {
		if stat, ok := stats.byTool[name]; ok {
			out.Set(name, stat.object())
		} else {
			out.Set(name, (&toolStat{}).object())
		}
	}
	for _, name := range stats.names {
		if _, known := out.Get(name); !known {
			out.Set(name, stats.byTool[name].object())
		}
	}
	return out
}

// errorCounts builds a tool_error_counts object covering every known tool.
func errorCounts(stats *toolStats, all []string) *jsonx.Object {
	out := jsonx.NewObject()
	for _, name := range all {
		failures := 0
		if stat, ok := stats.byTool[name]; ok {
			failures = stat.failure
		}
		out.Set(name, failures)
	}
	for _, name := range stats.names {
		if _, known := out.Get(name); !known {
			out.Set(name, stats.byTool[name].failure)
		}
	}
	return out
}

// roundTo rounds value to digits decimal places.
func roundTo(value float64, digits int) float64 {
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', digits, 64), 64)
	if err != nil {
		return value
	}
	return rounded
}

// rates returns the success and failure percentages over judged tool calls.
func (s *toolStat) rates() (float64, float64) {
	judged := s.success + s.failure
	if judged == 0 {
		return 0, 0
	}
	return roundTo(float64(s.success)/float64(judged)*100, 2), roundTo(float64(s.failure)/float64(judged)*100, 2)
}

// statistics serializes per-tool counts and rates in first-called order.
func (t *toolStats) statistics() *jsonx.Object {
	out := jsonx.NewObject()
	for _, name := range t.names {
		stat := t.byTool[name]
		success, failure := stat.rates()
		entry := stat.object()
		entry.Set("success_rate", success)
		entry.Set("failure_rate", failure)
		out.Set(name, entry)
	}
	return out
}

// byCount returns tool names sorted descending by call count, preserving first-called order on ties.
func (t *toolStats) byCount() []string {
	names := append([]string{}, t.names...)
	sort.SliceStable(names, func(i, j int) bool { return t.byTool[names[i]].count > t.byTool[names[j]].count })
	return names
}

// Stats holds aggregated statistics for a batch run.
type Stats struct {
	// Sorted descending by call count.
	Tools []ToolStat `json:"tools"`
	// Assistant reply reasoning counts and discarded row count.
	Turns     int     `json:"assistant_turns"`
	With      int     `json:"with_reasoning"`
	Without   int     `json:"without_reasoning"`
	Discarded int     `json:"discarded"`
	Seconds   float64 `json:"duration_seconds"`
	Usage     Usage   `json:"usage"`
}

// ToolStat holds call, outcome, and rate metrics for a single tool across a batch.
type ToolStat struct {
	Name        string  `json:"name"`
	Count       int     `json:"count"`
	Success     int     `json:"success"`
	Failure     int     `json:"failure"`
	SuccessRate float64 `json:"success_rate"`
	FailureRate float64 `json:"failure_rate"`
}

// statsOf builds a Stats summary from accumulated tool and reasoning counts.
func statsOf(tools *toolStats, reasoning reasoningStats) Stats {
	out := Stats{Turns: reasoning.total, With: reasoning.with, Without: reasoning.without}
	for _, name := range tools.byCount() {
		stat := tools.byTool[name]
		success, failure := stat.rates()
		out.Tools = append(out.Tools, ToolStat{Name: name, Count: stat.count, Success: stat.success, Failure: stat.failure,
			SuccessRate: success, FailureRate: failure})
	}
	return out
}

// readStatistics loads statisticsFile from dir, returning false if missing or unreadable.
func readStatistics(dir string) (Stats, bool) {
	data, err := os.ReadFile(filepath.Join(dir, statisticsFile))
	if err != nil {
		return Stats{}, false
	}
	decoded, err := jsonx.Decode(data)
	object, ok := decoded.(*jsonx.Object)
	if err != nil || !ok {
		return Stats{}, false
	}
	number := func(o *jsonx.Object, key string) float64 {
		f, _ := jsonx.Float(o.Value(key))
		return f
	}
	out := Stats{Seconds: number(object, "duration_seconds"), Discarded: int(number(object, "discarded_no_reasoning"))}
	if reasoning, ok := object.Value("reasoning_statistics").(*jsonx.Object); ok {
		out.Turns, out.With = int(number(reasoning, "total_assistant_turns")), int(number(reasoning, "turns_with_reasoning"))
		out.Without = int(number(reasoning, "turns_without_reasoning"))
	}
	if tools, ok := object.Value("tool_statistics").(*jsonx.Object); ok {
		for _, name := range tools.Keys() {
			stat, ok := tools.Value(name).(*jsonx.Object)
			if !ok {
				continue
			}
			out.Tools = append(out.Tools, ToolStat{Name: name, Count: int(number(stat, "count")), Success: int(number(stat, "success")),
				Failure: int(number(stat, "failure")), SuccessRate: number(stat, "success_rate"), FailureRate: number(stat, "failure_rate")})
		}
		sort.SliceStable(out.Tools, func(i, j int) bool { return out.Tools[i].Count > out.Tools[j].Count })
	}
	if usage, ok := object.Value("usage").(*jsonx.Object); ok {
		out.Usage = Usage{Input: int64(number(usage, "input_tokens")), Output: int64(number(usage, "output_tokens")),
			CacheRead: int64(number(usage, "cache_read_tokens")), CacheWrite: int64(number(usage, "cache_write_tokens")),
			Reasoning: int64(number(usage, "reasoning_tokens")), Calls: int64(number(usage, "api_calls")), Cost: number(usage, "cost_usd")}
	}
	return out, true
}

// counted filters out removed, summary, and system messages before computing trajectory statistics.
func counted(t *sessionsv1.Transcript) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range t.GetMessages() {
		if m.GetRemoved() || m.GetSummary() || m.GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			continue
		}
		out = append(out, m)
	}
	return out
}
