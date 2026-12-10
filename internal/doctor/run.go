package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	doctorconfig "github.com/nickheyer/icebath/v2/internal/doctor/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Ask configures which checks to run and whether to apply repairs.
type Ask struct {
	// Filter by area, check name, or feature prefix (runs all checks when empty).
	Only []string
	// Include Live checks (also enabled automatically when named explicitly in Only).
	Live bool
	// Skip Online and Live network checks.
	Offline bool
	// Apply repairs for eligible findings and re-run affected checks.
	Repair bool
	// Target a single finding reference (<check>/<finding>) for repair.
	Finding string
}

// Result captures the outcome of running a single Check.
type Result struct {
	Check Check
	// Findings returned after any repairs were applied.
	Findings []Finding
	// Repair outcomes in execution order.
	Repairs []Repaired
	Took    time.Duration
	// Dismissed finding references.
	dismissed map[string]bool
}

// Dismissed reports whether f has been dismissed.
func (r Result) Dismissed(f Finding) bool {
	return r.dismissed[r.Check.Ref(f)]
}

// Repaired records the outcome of a single finding repair.
type Repaired struct {
	// Finding reference (<check>/<finding>).
	Finding string
	// Summary message returned by the repair.
	Said string
	// Error returned by the repair, or nil on success.
	Err error
}

// Summary aggregates counts and fixes across all checks in a run.
type Summary struct {
	Checks                          int
	Good, Notes, Warnings, Failures int
	// Counts of succeeded and failed repairs.
	Repaired, Unrepaired int
	Dismissed            int
	// Non-dismissed warnings/failures with a Repair handler.
	Repairable int
	// Deduplicated remediation instructions in report order.
	Fixes []string
	Took  time.Duration
}

// Plan returns the ordered list of checks matching ask, or an error for an unknown filter or finding.
func (d *Doctor) Plan(cfg *config.Config, ask Ask) ([]Check, error) {
	all := d.all(cfg)
	if ask.Finding != "" {
		name, key, _ := strings.Cut(ask.Finding, "/")
		for _, check := range all {
			if check.Name == name && key != "" {
				return []Check{check}, nil
			}
		}
		return nil, fmt.Errorf("no doctor check named %s. Format findings as check/name as shown in the report.", strs.Typed(name))
	}
	var words []string
	for _, word := range ask.Only {
		if word = strings.ToLower(strings.TrimSpace(word)); word != "" {
			words = append(words, word)
		}
	}
	for _, word := range words {
		if !slices.ContainsFunc(all, func(check Check) bool { return picks(word, check) }) {
			var areas []string
			for _, area := range Areas() {
				areas = append(areas, string(area.ID))
			}
			return nil, fmt.Errorf("unknown doctor check %s. Specify an area (%s), check name, or feature prefix.",
				strs.Typed(word), strings.Join(areas, ", "))
		}
	}
	var plan []Check
	for _, check := range all {
		named := slices.Contains(words, check.Name)
		switch {
		case len(words) > 0 && !slices.ContainsFunc(words, func(word string) bool { return picks(word, check) }):
		case check.Reach == Live && !ask.Live && !named:
		case check.Reach != Local && ask.Offline && !named:
		default:
			plan = append(plan, check)
		}
	}
	slices.SortStableFunc(plan, func(a, b Check) int {
		return cmp.Or(cmp.Compare(a.Area.place(), b.Area.place()), cmp.Compare(a.Order, b.Order), strings.Compare(a.Name, b.Name))
	})
	return plan, nil
}

// picks reports whether word matches check by area, name, or feature prefix.
func picks(word string, check Check) bool {
	return word == string(check.Area) || word == strings.ToLower(check.Area.Title()) || word == check.Name ||
		strings.HasPrefix(check.Name, word+".")
}

// Run executes the planned checks concurrently up to the configured parallelism limit, invoking told as each finishes.
func (d *Doctor) Run(ctx context.Context, cfg *config.Config, ask Ask, told func(Result)) (Summary, error) {
	plan, err := d.Plan(cfg, ask)
	if err != nil {
		return Summary{}, err
	}
	began := time.Now()
	dismissed := strs.Set(cfg.GetStringSlice(doctorconfig.Dismissed)...)
	results := make([]*Result, len(plan))
	slots := make(chan struct{}, max(1, cfg.GetInt(doctorconfig.Parallel)))
	var group sync.WaitGroup
	var telling sync.Mutex
	for i, check := range plan {
		group.Go(func() {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			result := d.check(ctx, cfg, check, ask, dismissed)
			results[i] = &result
			telling.Lock()
			defer telling.Unlock()
			told(result)
		})
	}
	group.Wait()
	summary := Summary{Took: time.Since(began)}
	for _, result := range results {
		if result != nil {
			summary.add(*result)
		}
	}
	return summary, ctx.Err()
}

// add accumulates a check result into s.
func (s *Summary) add(result Result) {
	s.Checks++
	for _, repaired := range result.Repairs {
		if repaired.Err == nil {
			s.Repaired++
		} else {
			s.Unrepaired++
		}
	}
	for _, finding := range result.Findings {
		if result.Dismissed(finding) {
			s.Dismissed++
			continue
		}
		switch finding.Status {
		case Good:
			s.Good++
		case Note:
			s.Notes++
		case Warn:
			s.Warnings++
		case Fail:
			s.Failures++
		}
		if !finding.Wrong() {
			continue
		}
		if finding.Repair != nil {
			s.Repairable++
		}
		if fix := strings.TrimSpace(finding.Fix); fix != "" && !slices.Contains(s.Fixes, fix) {
			s.Fixes = append(s.Fixes, fix)
		}
	}
}

// check runs one check, applies eligible repairs, re-runs the check if repaired, and marks dismissed findings.
func (d *Doctor) check(ctx context.Context, cfg *config.Config, check Check, ask Ask, dismissed map[string]bool) Result {
	began := time.Now()
	result := Result{Check: check, Findings: d.attempt(ctx, cfg, check), dismissed: map[string]bool{}}
	if ask.Repair || ask.Finding != "" {
		for _, finding := range result.Findings {
			ref := check.Ref(finding)
			if finding.Repair == nil || finding.Status == Good || dismissed[ref] && ask.Finding != ref ||
				ask.Finding != "" && ask.Finding != ref {
				continue
			}
			result.Repairs = append(result.Repairs, d.repair(ctx, cfg, ref, finding))
		}
		if len(result.Repairs) > 0 && ctx.Err() == nil {
			result.Findings = d.attempt(ctx, cfg, check)
		}
	}
	for _, finding := range result.Findings {
		if ref := check.Ref(finding); dismissed[ref] {
			result.dismissed[ref] = true
		}
	}
	result.Took = time.Since(began)
	return result
}

// limit returns the timeout for check.
func (d *Doctor) limit(cfg *config.Config, check Check) time.Duration {
	switch {
	case check.Limit > 0:
		return check.Limit
	case check.Reach == Live:
		return cfg.GetDuration(doctorconfig.LiveTimeout)
	}
	return cfg.GetDuration(doctorconfig.Timeout)
}

// answer stores the result or panic value from a check or repair goroutine.
type answer struct {
	findings []Finding
	said     string
	err      error
	// Recovered panic value, nil if none.
	broke any
}

// await runs call in a goroutine with panic recovery until it returns or ctx is canceled.
func await(ctx context.Context, what string, call func() answer) (answer, bool) {
	done := make(chan answer, 1)
	go func() {
		defer func() {
			if broke := recover(); broke != nil {
				log.Error().Str("of", what).Str("panic", fmt.Sprint(broke)).Str("stack", string(debug.Stack())).
					Msg("Doctor check or repair panicked")
				done <- answer{broke: broke}
			}
		}()
		done <- call()
	}()
	select {
	case got := <-done:
		return got, true
	case <-ctx.Done():
		return answer{}, false
	}
}

// attempt executes check under its timeout and converts timeouts, cancellations, panics, and errors into findings.
func (d *Doctor) attempt(ctx context.Context, cfg *config.Config, check Check) []Finding {
	limit := d.limit(cfg, check)
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	got, ok := await(bounded, check.Name, func() answer {
		findings, err := check.Run(bounded, cfg)
		return answer{findings: findings, err: err}
	})
	late := errors.Is(bounded.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	switch {
	case ctx.Err() != nil:
		return []Finding{{Status: Note, Text: "Check stopped before completion", Key: "stopped"}}
	case !ok || late && got.err != nil:
		return []Finding{{Status: Warn, Text: "Check timed out after " + strs.Span(limit), Key: "late",
			Fix: "Run the check again. If it remains slow, raise the check time limit in Doctor settings."}}
	case got.broke != nil:
		return []Finding{{Status: Fail, Text: "Check panicked", Detail: strs.Line(fmt.Sprint(got.broke)), Key: "broke",
			Fix: "This is an icebath bug. See the log for details."}}
	case got.err != nil:
		return []Finding{{Status: Warn, Text: "Check failed", Detail: Said(got.err), Key: "failed"}}
	}
	return got.findings
}

// repair executes finding.Repair sequentially under RepairTimeout with panic recovery.
func (d *Doctor) repair(ctx context.Context, cfg *config.Config, ref string, finding Finding) Repaired {
	d.repairing.Lock()
	defer d.repairing.Unlock()
	limit := cfg.GetDuration(doctorconfig.RepairTimeout)
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	got, ok := await(bounded, ref, func() answer {
		said, err := finding.Repair(bounded)
		return answer{said: said, err: err}
	})
	switch {
	case ctx.Err() != nil:
		return Repaired{Finding: ref, Err: errors.New("Repair was canceled before completion.")}
	case !ok:
		return Repaired{Finding: ref, Err: fmt.Errorf("Repair timed out after %s.", strs.Span(limit))}
	case got.broke != nil:
		return Repaired{Finding: ref, Err: fmt.Errorf("Repair panicked: %v. This is an icebath bug.", got.broke)}
	}
	return Repaired{Finding: ref, Said: strs.Full(got.said), Err: got.err}
}

// Dismiss suppresses or restores a finding reference in config.
func (d *Doctor) Dismiss(cfg *config.Config, ref string, restore bool) error {
	ref = strings.TrimSpace(ref)
	name, key, ok := strings.Cut(ref, "/")
	if !ok || strings.TrimSpace(key) == "" {
		return errors.New("Format the finding as check/name as shown in the report (for example, sessions.store/index).")
	}
	if !slices.ContainsFunc(d.all(cfg), func(check Check) bool { return check.Name == name }) {
		return fmt.Errorf("no doctor check named %s", strs.Typed(name))
	}
	listed := slices.Clone(cfg.GetStringSlice(doctorconfig.Dismissed))
	at := slices.Index(listed, ref)
	switch {
	case restore && at < 0:
		return fmt.Errorf("%s is not dismissed", ref)
	case restore:
		listed = slices.Delete(listed, at, at+1)
	case at >= 0:
		return nil
	default:
		listed = append(listed, ref)
	}
	return cfg.Set(doctorconfig.Dismissed, listed)
}
