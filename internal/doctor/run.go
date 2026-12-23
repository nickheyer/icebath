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

	"github.com/lotekrelay/icebath/v2/internal/config"
	doctorconfig "github.com/lotekrelay/icebath/v2/internal/doctor/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// Client plans only client checks (Check.Client), for a client program that answers a server's ask. A filter that matches none of
	// them selects nothing instead of failing, because it may match a check on the server.
	Client bool
	// Joined says the calling client program sent its own checks in Extra, which join this process's checks.
	Joined bool
	Extra  []Check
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

// Repaired records how a single finding repair went.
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
	return Pick(d.checks(cfg, ask), ask)
}

// checks returns the candidate checks for ask: every registered check, and the calling client program's checks in Extra when ask is
// Joined.
func (d *Doctor) checks(cfg *config.Config, ask Ask) []Check {
	all := d.all(cfg)
	if ask.Joined {
		all = append(all, ask.Extra...)
	}
	return all
}

// Pick returns the checks in all that ask selects, in report order, or an error for an unknown filter or finding. With ask.Client set
// it keeps only client checks (Check.Client), and a filter that matches none of them selects nothing. A client program plans its own
// checks with it when it answers a server's ask.
func Pick(all []Check, ask Ask) ([]Check, error) {
	if ask.Client {
		all = slices.DeleteFunc(slices.Clone(all), func(check Check) bool { return !check.Client })
	}
	if ask.Finding != "" {
		name, key, _ := strings.Cut(ask.Finding, "/")
		for _, check := range all {
			if check.Name == name && key != "" {
				return []Check{check}, nil
			}
		}
		return nil, fmt.Errorf("No doctor check is named %s. Name a finding as check/name, as the report shows it.", strs.Typed(name))
	}
	var words []string
	for _, word := range ask.Only {
		if word = strings.ToLower(strings.TrimSpace(word)); word != "" {
			words = append(words, word)
		}
	}
	for _, word := range words {
		if !ask.Client && !slices.ContainsFunc(all, func(check Check) bool { return picks(word, check) }) {
			var areas []string
			for _, area := range Areas() {
				areas = append(areas, string(area.ID))
			}
			return nil, fmt.Errorf("No doctor check matches %s. Name an area (%s), a check, or the start of a check name.",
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

// Run executes the planned checks concurrently up to the configured parallelism limit, then runs any eligible repairs and single-check
// re-verifications sequentially in deterministic plan order, invoking told once as each check finishes.
func (d *Doctor) Run(ctx context.Context, cfg *config.Config, ask Ask, told func(Result)) (Summary, error) {
	plan, err := d.Plan(cfg, ask)
	if err != nil {
		return Summary{}, err
	}
	began := time.Now()
	dismissed := strs.Set(cfg.GetStringSlice(doctorconfig.Dismissed)...)
	results := make([]*Result, len(plan))
	pending := make([]bool, len(plan))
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
			started := time.Now()
			d.repairing.RLock()
			findings := d.attempt(ctx, cfg, check)
			d.repairing.RUnlock()
			result := Result{Check: check, Findings: findings, Took: time.Since(started), dismissed: map[string]bool{}}
			if (ask.Repair || ask.Finding != "") && eligibleRepairs(check, result.Findings, ask, dismissed) {
				results[i] = &result
				pending[i] = true
				return
			}
			markDismissed(&result, dismissed)
			results[i] = &result
			telling.Lock()
			defer telling.Unlock()
			told(result)
		})
	}
	group.Wait()
	for i, check := range plan {
		if !pending[i] || results[i] == nil {
			continue
		}
		result := results[i]
		started := time.Now()
		d.repairing.Lock()
		for _, finding := range result.Findings {
			ref := check.Ref(finding)
			if !shouldRepair(ref, finding, ask, dismissed) {
				continue
			}
			result.Repairs = append(result.Repairs, d.repairLocked(ctx, cfg, ref, finding, check.Grace))
		}
		if len(result.Repairs) > 0 && ctx.Err() == nil {
			result.Findings = d.attempt(ctx, cfg, check)
		}
		d.repairing.Unlock()
		result.Took += time.Since(started)
		markDismissed(result, dismissed)
		telling.Lock()
		told(*result)
		telling.Unlock()
	}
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

// shouldRepair reports whether finding should be repaired under ask and dismissed.
func shouldRepair(ref string, finding Finding, ask Ask, dismissed map[string]bool) bool {
	if finding.Repair == nil || finding.Status == Good {
		return false
	}
	if ask.Finding != "" {
		return ask.Finding == ref
	}
	return !dismissed[ref]
}

// eligibleRepairs reports whether any finding in findings should be repaired under ask and dismissed.
func eligibleRepairs(check Check, findings []Finding, ask Ask, dismissed map[string]bool) bool {
	for _, finding := range findings {
		if shouldRepair(check.Ref(finding), finding, ask, dismissed) {
			return true
		}
	}
	return false
}

// markDismissed populates result.dismissed for any findings matching dismissed references.
func markDismissed(result *Result, dismissed map[string]bool) {
	for _, finding := range result.Findings {
		if ref := result.Check.Ref(finding); dismissed[ref] {
			result.dismissed[ref] = true
		}
	}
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
	setting := doctorconfig.Timeout
	if check.Reach == Live {
		setting = doctorconfig.LiveTimeout
	}
	switch {
	case ctx.Err() != nil:
		return []Finding{{Status: Note, Text: "Check stopped before completion", Key: "stopped"}}
	case !ok || late && got.err != nil:
		return []Finding{{Status: Warn, Text: "Check timed out after " + strs.Span(limit), Key: "late",
			Fix: "Run the check again. If it remains slow, raise the " + setting + " setting."}}
	case got.broke != nil:
		return []Finding{{Status: Fail, Text: "Check panicked", Detail: strs.Line(fmt.Sprint(got.broke)), Key: "broke",
			Fix: "This is an icebath bug. See the log for details."}}
	case got.err != nil:
		return []Finding{{Status: Warn, Text: "Check failed", Detail: Said(got.err), Key: "failed"}}
	}
	return got.findings
}

// repairLocked executes finding.Repair under RepairTimeout, and grace more, with panic recovery while d.repairing is held.
func (d *Doctor) repairLocked(ctx context.Context, cfg *config.Config, ref string, finding Finding, grace time.Duration) Repaired {
	limit := cfg.GetDuration(doctorconfig.RepairTimeout) + grace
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

// Dismiss suppresses or restores a finding reference in config. ask brings the checks that the calling client program sent
// (Ask.Joined), so the server can dismiss a client check's finding.
func (d *Doctor) Dismiss(cfg *config.Config, ref string, restore bool, ask Ask) error {
	ref = strings.TrimSpace(ref)
	name, key, ok := strings.Cut(ref, "/")
	if !ok || strings.TrimSpace(key) == "" {
		return errors.New("Name the finding as check/name, as the report shows it, such as sessions.store/index.")
	}
	if !slices.ContainsFunc(d.checks(cfg, ask), func(check Check) bool { return check.Name == name }) {
		return fmt.Errorf("No doctor check is named %s.", strs.Typed(name))
	}
	listed := slices.Clone(cfg.GetStringSlice(doctorconfig.Dismissed))
	at := slices.Index(listed, ref)
	switch {
	case restore && at < 0:
		return fmt.Errorf("%s is not dismissed.", ref)
	case restore:
		listed = slices.Delete(listed, at, at+1)
	case at >= 0:
		return nil
	default:
		listed = append(listed, ref)
	}
	return cfg.Set(doctorconfig.Dismissed, listed)
}
