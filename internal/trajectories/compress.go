package trajectories

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	trajectoriesconfig "github.com/lotekrelay/icebath/v2/internal/trajectories/config"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Prefix prepended to compressed summaries, and fallback text when summarization fails.
const (
	summaryPrefix   = "[CONTEXT SUMMARY]:"
	summaryFallback = "[CONTEXT SUMMARY]: [Summary generation failed - previous turns contained tool calls and responses that have been " +
		"compressed to save context space.]"
)

// Length threshold for eliding the middle of long turns, plus head and tail character counts.
const (
	longTurn = 3000
	keptHead = 1500
	keptTail = 500
)

// Maximum backoff delay between summary retries.
const maxDelay = 30 * time.Second

// Settings contains resolved profile and per-job configuration for trajectory compression.
type Settings struct {
	Tokenizer                                    string
	Target, Summary                              int
	FirstSystem, FirstHuman, FirstGPT, FirstTool bool
	Last                                         int
	Temperature                                  float64
	Retries                                      int
	Delay                                        time.Duration
	Notice                                       bool
	NoticeText                                   string
	Suffix                                       string
	Concurrency                                  int
	Timeout                                      time.Duration
	Metrics, PerTrajectory                       bool
	MetricsFile                                  string
}

// settingsOf merges profile compression settings with per-job overrides.
func settingsOf(cfg *config.Config, o Options) Settings {
	s := Settings{Tokenizer: cfg.GetString(trajectoriesconfig.Tokenizer), Target: cfg.GetInt(trajectoriesconfig.Target),
		Summary: cfg.GetInt(trajectoriesconfig.Summary), FirstSystem: cfg.GetBool(trajectoriesconfig.FirstSystem),
		FirstHuman: cfg.GetBool(trajectoriesconfig.FirstHuman), FirstGPT: cfg.GetBool(trajectoriesconfig.FirstGPT),
		FirstTool: cfg.GetBool(trajectoriesconfig.FirstTool), Last: cfg.GetInt(trajectoriesconfig.Last),
		Temperature: cast.ToFloat64(cfg.Get(trajectoriesconfig.Temperature)), Retries: max(cfg.GetInt(trajectoriesconfig.Retries), 1),
		Delay: cfg.GetDuration(trajectoriesconfig.Delay), Notice: cfg.GetBool(trajectoriesconfig.Notice),
		NoticeText: cfg.GetString(trajectoriesconfig.NoticeText), Suffix: cfg.GetString(trajectoriesconfig.Suffix),
		Concurrency: max(cfg.GetInt(trajectoriesconfig.Concurrency), 1), Timeout: cfg.GetDuration(trajectoriesconfig.Timeout),
		Metrics: cfg.GetBool(trajectoriesconfig.Metrics), PerTrajectory: cfg.GetBool(trajectoriesconfig.PerTrajectory),
		MetricsFile: cfg.GetString(trajectoriesconfig.MetricsFile)}
	if o.Tokenizer != "" {
		s.Tokenizer = o.Tokenizer
	}
	if o.Target > 0 {
		s.Target = o.Target
	}
	if o.Summary > 0 {
		s.Summary = o.Summary
	}
	return s
}

// compressor summarizes the middle turns in trajectories exceeding the token budget.
type compressor struct {
	s Settings
	// Token counting function for the configured tokenizer.
	count func(text string) int
	// Auxiliary client for summary requests (nil for dry runs) and optional pinned provider:model.
	helpers *auxiliary.Client
	pinned  string
}

// errValue indicates a turn value that is not a string, slice, or JSON object.
var errValue = errors.New("turn value must be a string, list, or object")

// valueLen returns the rune count for strings or element count for slices and objects.
func valueLen(v any) (int, error) {
	switch x := v.(type) {
	case string:
		return utf8.RuneCountInString(x), nil
	case []any:
		return len(x), nil
	case *jsonx.Object:
		return x.Len(), nil
	}
	return 0, errValue
}

// tokens estimates the token count of a turn value.
func (c *compressor) tokens(value any) (int, error) {
	if !jsonx.Truthy(value) {
		return 0, nil
	}
	if s, ok := value.(string); ok {
		return c.count(s), nil
	}
	n, err := valueLen(value)
	return n / 4, err
}

// turnOf validates and returns turn as a JSON object.
func turnOf(turn any) (*jsonx.Object, error) {
	if o, ok := turn.(*jsonx.Object); ok {
		return o, nil
	}
	return nil, errors.New("turn must be an object")
}

// field returns the value for key in turn, or fallback if absent.
func field(turn *jsonx.Object, key string, fallback any) any {
	if v, ok := turn.Get(key); ok {
		return v
	}
	return fallback
}

// turnTokens returns estimated token counts for each turn in traj.
func (c *compressor) turnTokens(traj []any) ([]int, error) {
	out := make([]int, len(traj))
	for i, raw := range traj {
		turn, err := turnOf(raw)
		if err != nil {
			return nil, err
		}
		if out[i], err = c.tokens(field(turn, "value", "")); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// region computes the [start, end) range eligible for summarization after preserving
// configured first turns and the trailing N turns.
func (c *compressor) region(traj []any) (int, int, error) {
	n := len(traj)
	first := map[string]int{}
	for i, raw := range traj {
		turn, err := turnOf(raw)
		if err != nil {
			return 0, 0, err
		}
		switch from := field(turn, "from", "").(type) {
		case []any, *jsonx.Object:
			return 0, 0, fmt.Errorf("turn %d: from must be a single value", i)
		case string:
			if _, seen := first[from]; !seen {
				first[from] = i
			}
		}
	}
	protected := map[int]bool{}
	for _, keep := range []struct {
		role string
		on   bool
	}{{"system", c.s.FirstSystem}, {"human", c.s.FirstHuman}, {"gpt", c.s.FirstGPT}, {"tool", c.s.FirstTool}} {
		if i, ok := first[keep.role]; ok && keep.on {
			protected[i] = true
		}
	}
	for i := max(0, n-c.s.Last); i < n; i++ {
		protected[i] = true
	}
	start, end := 0, n
	for i := range protected {
		if i < n/2 {
			start = max(start, i+1)
		} else {
			end = min(end, i)
		}
	}
	return start, end, nil
}

// clean reports whether index i is a valid split point (not a tool result turn).
func clean(traj []any, i int) bool {
	if i >= len(traj) {
		return true
	}
	turn, ok := traj[i].(*jsonx.Object)
	if !ok || turn == nil {
		return true
	}
	from, has := turn.Get("from")
	return !has || from != "tool"
}

// snap finds the nearest clean split point within [least, most], searching forward first.
func snap(traj []any, i, least, most int) int {
	forward := i
	for forward < most && !clean(traj, forward) {
		forward++
	}
	if clean(traj, forward) {
		return forward
	}
	backward := i
	for backward > least && !clean(traj, backward) {
		backward--
	}
	return backward
}

// content formats turns in [start, until) for the summarization prompt, eliding long text turns.
func (c *compressor) content(traj []any, start, until int) (string, error) {
	parts := make([]string, 0, until-start)
	for i := start; i < until; i++ {
		turn, err := turnOf(traj[i])
		if err != nil {
			return "", err
		}
		value := field(turn, "value", "")
		n, err := valueLen(value)
		if err != nil {
			return "", fmt.Errorf("turn %d: %w", i, err)
		}
		text := jsonx.Text(value)
		if n > longTurn {
			s, ok := value.(string)
			if !ok {
				return "", fmt.Errorf("turn %d: value has %d items and is not text, so it cannot be shortened for summary", i, n)
			}
			text = contexts.ElideMiddle(s, keptHead, keptTail)
		}
		from, ok := field(turn, "from", "unknown").(string)
		if !ok {
			return "", fmt.Errorf("turn %d: from must be a string", i)
		}
		parts = append(parts, fmt.Sprintf("[Turn %d - %s]:\n%s", i, strings.ToUpper(from), text))
	}
	return strings.Join(parts, "\n\n"), nil
}

// prompt builds the summarization prompt for the auxiliary model.
func (c *compressor) prompt(content string) string {
	return fmt.Sprintf(`Summarize the following agent conversation turns concisely. This summary will replace these turns in the conversation history.

Write the summary from a neutral perspective describing what the assistant did and learned. Include:
1. Actions taken by the assistant (tool calls, searches, file operations)
2. Key information or results obtained
3. Any important decisions or findings
4. Relevant data, file names, values, or outputs

Keep the summary factual and informative. Target approximately %d tokens.

---
TURNS TO SUMMARIZE:
%s
---

Write only the summary, starting with "[CONTEXT SUMMARY]:" prefix.`, c.s.Summary, content)
}

// finished ensures the summary begins with summaryPrefix.
func finished(text string) string {
	text = strings.TrimSpace(text)
	switch {
	case strings.HasPrefix(text, summaryPrefix):
		return text
	case text == "":
		return summaryPrefix
	}
	return summaryPrefix + " " + text
}

// attempt requests one summary from the auxiliary model, failing if truncated by max tokens.
func (c *compressor) attempt(ctx context.Context, prompt string) (string, error) {
	temperature := c.s.Temperature
	answer, err := c.helpers.Ask(ctx, auxiliary.Request{Task: trajectoriesconfig.Task, Messages: auxiliary.Prompt("", prompt),
		MaxTokens: c.s.Summary * 2, Temperature: &temperature, Entry: c.pinned})
	if err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(answer.Finish), "length") {
		return "", errors.New("summary reached the token limit and is incomplete")
	}
	return finished(answer.Text), nil
}

// backoff computes exponential backoff with up to 50% jitter, capped at maxDelay.
func (c *compressor) backoff(attempt int) time.Duration {
	delay := math.Min(float64(c.s.Delay)*math.Pow(2, float64(attempt-1)), float64(maxDelay))
	return time.Duration(delay + rand.Float64()*0.5*delay)
}

// summary generates a summary with retries, returning summaryFallback after exhausting attempts.
func (c *compressor) summary(ctx context.Context, content string, m *Metrics) (string, error) {
	prompt := c.prompt(content)
	for attempt := 0; attempt < c.s.Retries; attempt++ {
		m.Calls++
		summary, err := c.attempt(ctx, prompt)
		if err == nil {
			return summary, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		m.Errors++
		log.Warn().Err(err).Int("attempt", attempt+1).Msg("Trajectory summary request failed")
		if attempt == c.s.Retries-1 {
			break
		}
		timer := time.NewTimer(c.backoff(attempt + 1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return summaryFallback, nil
}

// plan computes the [start, until) range to summarize and populates initial metrics, returning false if no compression is needed.
func (c *compressor) plan(traj []any, m *Metrics) (int, int, bool, error) {
	counts, err := c.turnTokens(traj)
	if err != nil {
		return 0, 0, false, err
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	m.OriginalTurns, m.CompressedTurns = len(traj), len(traj)
	m.OriginalTokens, m.CompressedTokens = total, total
	if total <= c.s.Target {
		m.Skipped = true
		return 0, 0, false, nil
	}
	m.OverLimit = true
	start, end, err := c.region(traj)
	if err != nil {
		return 0, 0, false, err
	}
	start = snap(traj, start, start, end)
	if start >= end {
		return 0, 0, false, nil
	}
	target := total - c.s.Target + c.s.Summary
	accumulated, until := 0, start
	for i := start; i < end; i++ {
		accumulated += counts[i]
		until = i + 1
		if accumulated >= target {
			break
		}
	}
	if accumulated < target && until < end {
		until = end
	}
	until = snap(traj, until, start, end)
	inside := 0
	for i := start; i < until; i++ {
		inside += counts[i]
	}
	if until <= start || inside <= c.s.Summary {
		return 0, 0, false, nil
	}
	m.Start, m.End, m.Region = start, until, until-start
	return start, until, true, nil
}

// assemble builds the compressed trajectory with optional system notice, summary turn, and trailing turns.
func (c *compressor) assemble(traj []any, start, until int, summary string, m *Metrics) ([]any, error) {
	out := make([]any, 0, start+1+len(traj)-until)
	for i, raw := range traj[:start] {
		turn := raw.(*jsonx.Object).Clone()
		if turn.Value("from") == "system" && c.s.Notice {
			value, ok := turn.Get("value")
			if !ok {
				return nil, fmt.Errorf("turn %d: system turn is missing a value for the summary notice", i)
			}
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("turn %d: system turn value must be a string for the summary notice", i)
			}
			turn.Set("value", text+c.s.NoticeText)
		}
		out = append(out, turn)
	}
	out = append(out, jsonx.NewObject("from", "human", "value", summary))
	for _, raw := range traj[until:] {
		out = append(out, raw.(*jsonx.Object).Clone())
	}
	counts, err := c.turnTokens(out)
	if err != nil {
		return nil, err
	}
	tokens := 0
	for _, n := range counts {
		tokens += n
	}
	m.CompressedTurns, m.CompressedTokens = len(out), tokens
	m.TurnsRemoved, m.TokensSaved = m.OriginalTurns-m.CompressedTurns, m.OriginalTokens-m.CompressedTokens
	m.Ratio = float64(m.CompressedTokens) / float64(max(m.OriginalTokens, 1))
	m.Compressed, m.OverLimit = true, m.CompressedTokens > c.s.Target
	return out, nil
}

// compress plans and compresses a single conversations array (dry runs skip summarization).
func (c *compressor) compress(ctx context.Context, conversations any, dry bool) (any, *Metrics, error) {
	m := newMetrics()
	traj, ok := conversations.([]any)
	if !ok {
		return nil, nil, errors.New("conversations must be a list of turns")
	}
	start, until, ok, err := c.plan(traj, m)
	if err != nil || !ok || dry {
		return conversations, m, err
	}
	content, err := c.content(traj, start, until)
	if err != nil {
		return nil, nil, err
	}
	summary, err := c.summary(ctx, content, m)
	if err != nil {
		return nil, nil, err
	}
	out, err := c.assemble(traj, start, until, summary, m)
	if err != nil {
		return nil, nil, err
	}
	return out, m, nil
}

// entry compresses a single trajectory object and attaches per-trajectory metrics when enabled.
func (c *compressor) entry(ctx context.Context, line any, dry bool) (any, *Metrics, error) {
	object, ok := line.(*jsonx.Object)
	if !ok {
		return line, newMetrics(), nil
	}
	conversations, has := object.Get("conversations")
	if !has {
		return line, newMetrics(), nil
	}
	compressed, m, err := c.compress(ctx, conversations, dry)
	if err != nil {
		return nil, nil, err
	}
	out := object.Clone()
	out.Set("conversations", compressed)
	if c.s.PerTrajectory && m.Compressed {
		out.Set("compression_metrics", m.object())
	}
	return out, m, nil
}
