package insights

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Carry describes one usage entry split from a session's rows or counter remainder for attribution onto another session.
type Carry struct {
	// Task is the source row's helper task, or empty for primary turns and counter remainders.
	Task                                            string
	Model, Provider, BaseURL                        string
	Input, Output, CacheRead, CacheWrite, Reasoning int64
	Calls                                           int64
	Estimated, Actual                               float64
	CostStatus, CostSource                          string
}

// CarrySource reads a session's compaction lineage, metadata, and per-model usage rows (implemented by sessions.Store).
type CarrySource interface {
	Lineage(ctx context.Context, id string) ([]string, error)
	Get(ctx context.Context, id string) (*sessionsv1.Session, error)
	Usages(ctx context.Context, ids []string) ([]Row, error)
}

// Carried splits a session's usage rows and any unattributed counter remainder into Carry entries,
// preserving per-row routes, unpriced and included call splits, and cost attribution metadata.
func Carried(session *sessionsv1.Session, rows []Row) []Carry {
	var out []Carry
	var counted Usage
	for _, row := range rows {
		if Owned(row) {
			counted = counted.add(row.Usage)
		}
		out = append(out, carryRow(row)...)
	}
	usage := session.GetUsage()
	rest := Carry{
		Model:      session.GetModel(),
		Provider:   session.GetProvider(),
		BaseURL:    session.GetBaseUrl(),
		Input:      max(usage.GetInput()-counted.Input, 0),
		Output:     max(usage.GetOutput()-counted.Output, 0),
		CacheRead:  max(usage.GetCacheRead()-counted.CacheRead, 0),
		CacheWrite: max(usage.GetCacheWrite()-counted.CacheWrite, 0),
		Reasoning:  max(usage.GetReasoning()-counted.Reasoning, 0),
		Calls:      max(usage.GetApiCalls()-counted.Calls, 0),
		Estimated:  Beyond(usage.GetEstimatedCost(), counted.Cost),
		Actual:     Beyond(usage.GetActualCost(), counted.Actual),
		CostStatus: usage.GetCostStatus(),
		CostSource: usage.GetCostSource(),
	}
	if rest.any() {
		out = append(out, rest)
	}
	return out
}

// CarryLineage collects carried usage entries across fork and every existing segment in its compaction lineage.
func CarryLineage(ctx context.Context, source CarrySource, fork string) ([]Carry, error) {
	chain, err := source.Lineage(ctx, fork)
	if err != nil || len(chain) == 0 {
		chain = []string{fork}
	}
	var out []Carry
	for _, seg := range chain {
		// Get blocks until queued usage writes are flushed, ensuring complete counters and rows.
		session, err := source.Get(ctx, seg)
		if err != nil {
			if errors.Is(err, fault.ErrNotFound) {
				continue
			}
			return nil, err
		}
		rows, err := source.Usages(ctx, []string{seg})
		if err != nil {
			return nil, err
		}
		out = append(out, Carried(session, rows)...)
	}
	return out, nil
}

// any reports whether c carries any calls, tokens, or costs.
func (c Carry) any() bool {
	return c.Calls > 0 || c.Input > 0 || c.Output > 0 || c.CacheRead > 0 || c.CacheWrite > 0 || c.Reasoning > 0 ||
		c.Estimated != 0 || c.Actual != 0
}

// carryRow splits a single usage row into Carry entries, preserving unpriced and included call counts.
func carryRow(row Row) []Carry {
	route := Carry{Task: row.Task, Model: row.Model, Provider: row.Provider, BaseURL: row.BaseURL}
	unpriced := min(row.Unpriced, row.Calls)
	included := min(row.Included, row.Calls-unpriced)
	var out []Carry
	for _, part := range []struct {
		calls  int64
		status string
	}{{unpriced, Unpriced}, {included, Included}} {
		if part.calls > 0 {
			split := route
			split.Calls, split.CostStatus = part.calls, part.status
			out = append(out, split)
		}
	}
	whole := route
	whole.Input, whole.Output, whole.CacheRead, whole.CacheWrite, whole.Reasoning = row.Input, row.Output, row.CacheRead, row.CacheWrite, row.Reasoning
	whole.Calls, whole.Estimated, whole.Actual, whole.CostSource = row.Calls-unpriced-included, row.Cost, row.Actual, row.CostSource
	switch {
	case whole.Calls > 0 && row.CostStatus != "" && row.CostStatus != Unpriced && row.CostStatus != Included:
		whole.CostStatus = row.CostStatus
	case whole.Calls > 0:
		whole.CostStatus = Estimated
	case row.Calls > 0:
		// All calls were already split above, so emit remaining tokens without a call count.
	case row.Unpriced > 0:
		whole.CostStatus = Unpriced
	case row.Included > 0:
		whole.CostStatus = Included
	case row.CostStatus != "":
		whole.CostStatus = row.CostStatus
	}
	if whole.any() {
		out = append(out, whole)
	}
	return out
}
