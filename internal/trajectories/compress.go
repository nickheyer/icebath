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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Start of every summary a compression puts in the place of turns, and the summary given when none could be had
const (
	summaryPrefix   = "[CONTEXT SUMMARY]:"
	summaryFallback = "[CONTEXT SUMMARY]: [Summary generation failed - previous turns contained tool calls and responses that have been " +
		"compressed to save context space.]"
)

// Characters of a turn past which its middle is left out of what the summary is asked of, and those of its start and end kept then
const (
	longTurn = 3000
	keptHead = 1500
	keptTail = 500
)

// Longest wait before a summary is asked for again
const maxDelay = 30 * time.Second

// How one compression runs: the settings of the profile with what the compression asked over them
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

// The settings of the profile, with the tokenizer, the budget and the size of a summary the compression asked for over them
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

// Shrinks trajectories to the token budget, a summary a helper model writes replacing the middle of each that runs over it
type compressor struct {
	s Settings
	// Tokens of a text as the tokenizer counts them
	count func(text string) int
	// Helper models of the profile, nil for a dry run that asks for no summary, and the provider:model of the profile the summaries are
	// pinned to, empty for the helper models of the task
	helpers *auxiliary.Client
	pinned  string
}

// A turn's value that is neither text, a list nor an object
var errValue = errors.New("a turn value must be text, a list or an object")

// Length of a turn's value: the characters of text, the items of a list or an object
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

// Tokens of a turn's value: none for one that holds nothing, the tokenizer's count of text, a quarter of the length of anything else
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

// A turn as the object it must be
func turnOf(turn any) (*jsonx.Object, error) {
	if o, ok := turn.(*jsonx.Object); ok {
		return o, nil
	}
	return nil, errors.New("a turn must be an object")
}

// Value of a field of a turn, the fallback when it has none
func field(turn *jsonx.Object, key string, fallback any) any {
	if v, ok := turn.Get(key); ok {
		return v
	}
	return fallback
}

// Tokens of every turn in order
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

// The region that may be summarized: after the first turn of each speaker the settings keep and before the last turns they keep, each
// protected turn in the first half moving the start past it and each in the second half the end before it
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

// clean reports whether a boundary at i keeps each agent call with its results, which is true when the turn at i is not a tool result turn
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

// The nearest clean boundary from i within least and most, forward first so a turn of results joins the call it answers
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

// The turns from start up to until as the summary is asked of them, the middle of a long one left out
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
				return "", fmt.Errorf("turn %d: its value has %d items and is not text, and only text can be shortened for the summary", i, n)
			}
			text = contexts.ElideMiddle(s, keptHead, keptTail)
		}
		from, ok := field(turn, "from", "unknown").(string)
		if !ok {
			return "", fmt.Errorf("turn %d: from must be text", i)
		}
		parts = append(parts, fmt.Sprintf("[Turn %d - %s]:\n%s", i, strings.ToUpper(from), text))
	}
	return strings.Join(parts, "\n\n"), nil
}

// What the helper model is asked: a neutral summary of the turns, of about the size of a summary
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

// The summary as a turn holds it, its prefix once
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

// One summary asked of the helper model. A reply cut at its most tokens fails the attempt
func (c *compressor) attempt(ctx context.Context, prompt string) (string, error) {
	temperature := c.s.Temperature
	answer, err := c.helpers.Ask(ctx, auxiliary.Request{Task: trajectoriesconfig.Task, Messages: auxiliary.Prompt("", prompt),
		MaxTokens: c.s.Summary * 2, Temperature: &temperature, Entry: c.pinned})
	if err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(answer.Finish), "length") {
		return "", errors.New("the summary reached its token limit, so it is incomplete")
	}
	return finished(answer.Text), nil
}

// Wait before the next summary is asked for: the wait of the settings doubled for each attempt made, at most half a minute, and up to half
// of it again by chance
func (c *compressor) backoff(attempt int) time.Duration {
	delay := math.Min(float64(c.s.Delay)*math.Pow(2, float64(attempt-1)), float64(maxDelay))
	return time.Duration(delay + rand.Float64()*0.5*delay)
}

// A summary of the content, asked for again after a failure while attempts are left, the stand-in once none is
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
		log.Warn().Err(err).Int("attempt", attempt+1).Msg("A summary of a trajectory failed")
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

// The region to summarize, from start up to until, with the metrics of the trajectory as it is. false when nothing can shrink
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

// The trajectory compressed: the turns before the region, a system turn among them told summaries may stand in, the summary as a turn of
// the user, then the turns after it, with the metrics of the result
func (c *compressor) assemble(traj []any, start, until int, summary string, m *Metrics) ([]any, error) {
	out := make([]any, 0, start+1+len(traj)-until)
	for i, raw := range traj[:start] {
		turn := raw.(*jsonx.Object).Clone()
		if turn.Value("from") == "system" && c.s.Notice {
			value, ok := turn.Get("value")
			if !ok {
				return nil, fmt.Errorf("turn %d: the system turn has no value to take the summary notice", i)
			}
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("turn %d: the value of the system turn must be text to take the summary notice", i)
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

// One trajectory compressed to the budget, the trajectory as it was when it needs nothing. A dry run plans and asks for no summary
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

// One line of a file of trajectories compressed: its conversations shrunk, carrying its metrics when it was compressed and the settings
// ask for them. A line that is no object or has no conversations as it was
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
