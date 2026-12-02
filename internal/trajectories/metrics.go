package trajectories

import (
	"slices"
	"strconv"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// What the compression of one trajectory came to
type Metrics struct {
	OriginalTokens   int `json:"original_tokens"`
	CompressedTokens int `json:"compressed_tokens"`
	TokensSaved      int `json:"tokens_saved"`
	// Tokens after over tokens before, 1 for one left as it was
	Ratio           float64 `json:"compression_ratio"`
	OriginalTurns   int     `json:"original_turns"`
	CompressedTurns int     `json:"compressed_turns"`
	TurnsRemoved    int     `json:"turns_removed"`
	// The turns the summary took the place of, from Start up to End, -1 for none
	Start  int `json:"start_idx"`
	End    int `json:"end_idx"`
	Region int `json:"turns_count"`
	// A summary took the place of turns, it still holds more than the budget, or it held less than the budget so it was left as it was
	Compressed bool `json:"was_compressed"`
	OverLimit  bool `json:"still_over_limit"`
	Skipped    bool `json:"skipped_under_target"`
	// Summaries asked for, and those that failed
	Calls  int `json:"summarization_api_calls"`
	Errors int `json:"summarization_errors"`
}

// Metrics of a trajectory nothing was done to yet
func newMetrics() *Metrics {
	return &Metrics{Ratio: 1, Start: -1, End: -1}
}

// Value rounded to the digits after the point, as Python's round does
func rounded(value float64, digits int) float64 {
	out, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', digits, 64), 64)
	if err != nil {
		return value
	}
	return out
}

// The metrics as a compressed trajectory carries them, the region of the summary nested after the turns removed
func (m *Metrics) object() *jsonx.Object {
	return jsonx.NewObject("original_tokens", m.OriginalTokens, "compressed_tokens", m.CompressedTokens, "tokens_saved", m.TokensSaved,
		"compression_ratio", rounded(m.Ratio, 4), "original_turns", m.OriginalTurns, "compressed_turns", m.CompressedTurns,
		"turns_removed", m.TurnsRemoved, "compression_region", jsonx.NewObject("start_idx", m.Start, "end_idx", m.End, "turns_count", m.Region),
		"was_compressed", m.Compressed, "still_over_limit", m.OverLimit, "skipped_under_target", m.Skipped,
		"summarization_api_calls", m.Calls, "summarization_errors", m.Errors)
}

// What a compression came to over every trajectory
type Aggregate struct {
	Total, Compressed, Skipped, OverLimit, Failed int
	TokensBefore, TokensAfter, TokensSaved        int64
	TurnsBefore, TurnsAfter, TurnsRemoved         int64
	Calls, Errors                                 int
	Ratios                                        []float64
	Saved, Removed                                []int
	Started, Ended                                string
	Seconds                                       float64
}

// Adds the metrics of one trajectory to the totals
func (a *Aggregate) add(m *Metrics) {
	a.Total++
	a.TokensBefore += int64(m.OriginalTokens)
	a.TokensAfter += int64(m.CompressedTokens)
	a.TokensSaved += int64(m.TokensSaved)
	a.TurnsBefore += int64(m.OriginalTurns)
	a.TurnsAfter += int64(m.CompressedTurns)
	a.TurnsRemoved += int64(m.TurnsRemoved)
	a.Calls += m.Calls
	a.Errors += m.Errors
	if m.Compressed {
		a.Compressed++
		a.Ratios = append(a.Ratios, m.Ratio)
		a.Saved = append(a.Saved, m.TokensSaved)
		a.Removed = append(a.Removed, m.TurnsRemoved)
	}
	if m.Skipped {
		a.Skipped++
	}
	if m.OverLimit {
		a.OverLimit++
	}
}

// Mean of the values, the fallback when there are none, which keeps its kind as Python's round keeps an int
func mean[T int | float64](values []T, fallback any, digits int) any {
	if len(values) == 0 {
		return fallback
	}
	return average(values, digits, 0)
}

// Share of a part in a whole of at least one, rounded to four places
func share(part, whole int64) float64 {
	return rounded(float64(part)/float64(max(whole, 1)), 4)
}

// The totals as compression_metrics.json writes them: the summary, the tokens, the turns, the averages over what was compressed, the
// summaries and the time it took
func (a *Aggregate) object() *jsonx.Object {
	return jsonx.NewObject(
		"summary", jsonx.NewObject("total_trajectories", a.Total, "trajectories_compressed", a.Compressed,
			"trajectories_skipped_under_target", a.Skipped, "trajectories_still_over_limit", a.OverLimit, "trajectories_failed", a.Failed,
			"compression_rate", share(int64(a.Compressed), int64(a.Total))),
		"tokens", jsonx.NewObject("total_before", a.TokensBefore, "total_after", a.TokensAfter, "total_saved", a.TokensSaved,
			"overall_compression_ratio", share(a.TokensAfter, a.TokensBefore)),
		"turns", jsonx.NewObject("total_before", a.TurnsBefore, "total_after", a.TurnsAfter, "total_removed", a.TurnsRemoved),
		"averages", jsonx.NewObject("avg_compression_ratio", mean(a.Ratios, 1.0, 4),
			"avg_tokens_saved_per_compressed", mean(a.Saved, 0, 1), "avg_turns_removed_per_compressed", mean(a.Removed, 0, 2)),
		"summarization", jsonx.NewObject("total_api_calls", a.Calls, "total_errors", a.Errors,
			"success_rate", rounded(1-float64(a.Errors)/float64(max(a.Calls, 1)), 4)),
		"processing", jsonx.NewObject("start_time", a.Started, "end_time", a.Ended, "duration_seconds", rounded(a.Seconds, 2)),
	)
}

// Tokens after over tokens before, in all
func (a *Aggregate) Ratio() float64 {
	return share(a.TokensAfter, a.TokensBefore)
}

// Mean of the values rounded to the digits after the point, none for no values
func average[T int | float64](values []T, digits int, none float64) float64 {
	if len(values) == 0 {
		return none
	}
	sum := 0.0
	for _, v := range values {
		sum += float64(v)
	}
	return rounded(sum/float64(len(values)), digits)
}

// Mean ratio of the trajectories compressed, 1 for none
func (a *Aggregate) AverageRatio() float64 { return average(a.Ratios, 4, 1) }

// Mean tokens saved of the trajectories compressed
func (a *Aggregate) AverageSaved() float64 { return average(a.Saved, 1, 0) }

// Mean turns removed of the trajectories compressed
func (a *Aggregate) AverageRemoved() float64 { return average(a.Removed, 2, 0) }

// Share of the summaries asked for that came
func (a *Aggregate) SuccessRate() float64 {
	return rounded(1-float64(a.Errors)/float64(max(a.Calls, 1)), 4)
}

// Least, most and middle of the ratios and of the tokens saved of the trajectories compressed, as the report of a compression spreads them
func (a *Aggregate) Spread() (ratios [3]float64, saved [3]int) {
	if len(a.Ratios) == 0 {
		return
	}
	r, s := slices.Clone(a.Ratios), slices.Clone(a.Saved)
	slices.Sort(r)
	slices.Sort(s)
	return [3]float64{r[0], r[len(r)-1], r[len(r)/2]}, [3]int{s[0], s[len(s)-1], s[len(s)/2]}
}
