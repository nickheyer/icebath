package server

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Calls of one tool, and how many of those judged succeeded and failed
type toolStat struct{ count, success, failure int }

// Calls of each tool, the tools in the order they were first called
type toolStats struct {
	names  []string
	byTool map[string]*toolStat
}

func newToolStats() *toolStats { return &toolStats{byTool: map[string]*toolStat{}} }

// Calls of the tool, counted from nothing the first time it is named
func (t *toolStats) of(name string) *toolStat {
	stat, ok := t.byTool[name]
	if !ok {
		stat = &toolStat{}
		t.byTool[name] = stat
		t.names = append(t.names, name)
	}
	return stat
}

// Adds every count of other to these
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

// Calls made in all
func (t *toolStats) calls() int {
	total := 0
	for _, stat := range t.byTool {
		total += stat.count
	}
	return total
}

// Replies of the agent, and how many held reasoning and how many did not
type reasoningStats struct{ total, with, without int }

func (r *reasoningStats) merge(other reasoningStats) {
	r.total += other.total
	r.with += other.with
	r.without += other.without
}

// The counts as the statistics file writes them
func (r reasoningStats) object() *jsonx.Object {
	return jsonx.NewObject("total_assistant_turns", r.total, "turns_with_reasoning", r.with, "turns_without_reasoning", r.without)
}

// Whether a result of a tool counts as a success: one that reads as JSON fails with an error, an error in its content or success false, and
// one that does not fails when it is empty or starts with error:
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

// Calls of each tool among the messages, each result judged against the call it answers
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

// Replies of the agent among the messages, those that hold reasoning in a scratchpad or as the model's own, and whether any does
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

// The counts of a tool as a row writes them
func (s *toolStat) object() *jsonx.Object {
	return jsonx.NewObject("count", s.count, "success", s.success, "failure", s.failure)
}

// Counts of every tool there is, nothing for one not called, so every row has the same fields. Then those of a tool not among them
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

// Failures of every tool there is, none for one not called. Then those of a tool not among them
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

// Value rounded to the digits after the point, as Python's round does
func roundTo(value float64, digits int) float64 {
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', digits, 64), 64)
	if err != nil {
		return value
	}
	return rounded
}

// Percent of the judged calls that succeeded and failed, none when none was judged
func (s *toolStat) rates() (float64, float64) {
	judged := s.success + s.failure
	if judged == 0 {
		return 0, 0
	}
	return roundTo(float64(s.success)/float64(judged)*100, 2), roundTo(float64(s.failure)/float64(judged)*100, 2)
}

// Every tool's counts with its rates, in the order the tools were first called, as the statistics file writes them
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

// Tools by how often they were called, most first, those called as often in the order they were first called
func (t *toolStats) byCount() []string {
	names := append([]string{}, t.names...)
	sort.SliceStable(names, func(i, j int) bool { return t.byTool[names[i]].count > t.byTool[names[j]].count })
	return names
}

// Statistics of a run of a batch as its page shows them
type Stats struct {
	// Busiest first
	Tools []ToolStat `json:"tools"`
	// Replies of the agent, those that held reasoning and those that did not, and rows discarded for holding none
	Turns     int     `json:"assistant_turns"`
	With      int     `json:"with_reasoning"`
	Without   int     `json:"without_reasoning"`
	Discarded int     `json:"discarded"`
	Seconds   float64 `json:"duration_seconds"`
	Usage     Usage   `json:"usage"`
}

// Calls of one tool across the rows, and the percent of those judged that succeeded and failed
type ToolStat struct {
	Name        string  `json:"name"`
	Count       int     `json:"count"`
	Success     int     `json:"success"`
	Failure     int     `json:"failure"`
	SuccessRate float64 `json:"success_rate"`
	FailureRate float64 `json:"failure_rate"`
}

// The statistics as they stand of the counts of the tools and the reasoning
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

// The statistics file of the batch in the folder as its page shows it, false when there is none or it does not read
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

// Messages a row's statistics are counted from, the same its trajectory is made of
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
