package trajectories

import (
	"slices"
	"strconv"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Metrics records compression statistics for a single trajectory.
type Metrics struct {
	OriginalTokens   int `json:"original_tokens"`
	CompressedTokens int `json:"compressed_tokens"`
	TokensSaved      int `json:"tokens_saved"`
	// Compression ratio (compressed / original tokens; 1.0 if unchanged).
	Ratio           float64 `json:"compression_ratio"`
	OriginalTurns   int     `json:"original_turns"`
	CompressedTurns int     `json:"compressed_turns"`
	TurnsRemoved    int     `json:"turns_removed"`
	// Index range [Start, End) of turns replaced by the summary, or -1 if none.
	Start  int `json:"start_idx"`
	End    int `json:"end_idx"`
	Region int `json:"turns_count"`
	// Compression outcome flags.
	Compressed bool `json:"was_compressed"`
	OverLimit  bool `json:"still_over_limit"`
	Skipped    bool `json:"skipped_under_target"`
	// Summary request and error counts.
	Calls  int `json:"summarization_api_calls"`
	Errors int `json:"summarization_errors"`
}

// newMetrics returns zero-value metrics initialized for an uncompressed trajectory.
func newMetrics() *Metrics {
	return &Metrics{Ratio: 1, Start: -1, End: -1}
}

// rounded rounds value to digits decimal places.
func rounded(value float64, digits int) float64 {
	out, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', digits, 64), 64)
	if err != nil {
		return value
	}
	return out
}

// object serializes m as an ordered JSON object.
func (m *Metrics) object() *jsonx.Object {
	return jsonx.NewObject("original_tokens", m.OriginalTokens, "compressed_tokens", m.CompressedTokens, "tokens_saved", m.TokensSaved,
		"compression_ratio", rounded(m.Ratio, 4), "original_turns", m.OriginalTurns, "compressed_turns", m.CompressedTurns,
		"turns_removed", m.TurnsRemoved, "compression_region", jsonx.NewObject("start_idx", m.Start, "end_idx", m.End, "turns_count", m.Region),
		"was_compressed", m.Compressed, "still_over_limit", m.OverLimit, "skipped_under_target", m.Skipped,
		"summarization_api_calls", m.Calls, "summarization_errors", m.Errors)
}

// Aggregate summarizes compression totals across all trajectories in a job.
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

// add accumulates metrics from a single trajectory into a.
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

// mean returns the rounded average of values, or fallback if empty.
func mean[T int | float64](values []T, fallback any, digits int) any {
	if len(values) == 0 {
		return fallback
	}
	return average(values, digits, 0)
}

// share computes part/whole rounded to four decimal places, guarding against zero.
func share(part, whole int64) float64 {
	return rounded(float64(part)/float64(max(whole, 1)), 4)
}

// object serializes a into the structured metrics report format.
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

// Ratio returns the overall token compression ratio.
func (a *Aggregate) Ratio() float64 {
	return share(a.TokensAfter, a.TokensBefore)
}

// average computes the rounded mean of values, returning none if empty.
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

// AverageRatio returns the mean compression ratio across compressed trajectories (1 if none).
func (a *Aggregate) AverageRatio() float64 { return average(a.Ratios, 4, 1) }

// AverageSaved returns the mean tokens saved per compressed trajectory.
func (a *Aggregate) AverageSaved() float64 { return average(a.Saved, 1, 0) }

// AverageRemoved returns the mean turns removed per compressed trajectory.
func (a *Aggregate) AverageRemoved() float64 { return average(a.Removed, 2, 0) }

// SuccessRate returns the fraction of summary requests that succeeded.
func (a *Aggregate) SuccessRate() float64 {
	return rounded(1-float64(a.Errors)/float64(max(a.Calls, 1)), 4)
}

// Spread returns the [min, max, median] for compression ratios and tokens saved.
func (a *Aggregate) Spread() (ratios [3]float64, saved [3]int) {
	if len(a.Ratios) == 0 {
		return
	}
	r, s := slices.Clone(a.Ratios), slices.Clone(a.Saved)
	slices.Sort(r)
	slices.Sort(s)
	return [3]float64{r[0], r[len(r)-1], r[len(r)/2]}, [3]int{s[0], s[len(s)-1], s[len(s)/2]}
}
