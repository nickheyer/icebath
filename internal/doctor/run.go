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

// What a run of the checks is asked to do
type Ask struct {
	// Checks to run, each word an area, the name of a check or the start of one before a dot; every check when none
	Only []string
	// Live checks run too. A live check named whole among Only runs without it
	Live bool
	// Checks that reach the network are left out
	Offline bool
	// What can be repaired is repaired, and the check of each repair is run again after it
	Repair bool
	// The one finding to repair, as Check.Ref names it, which alone of all is repaired: its check alone runs
	Finding string
}

// What one check came to in a run
type Result struct {
	Check Check
	// What it found, after the repairs made when there were any
	Findings []Finding
	// What each repair of its findings came to, in the order they were made
	Repairs []Repaired
	Took    time.Duration
	// Findings the person dismissed, by their names across icebath
	dismissed map[string]bool
}

// Whether the person dismissed the finding of the result
func (r Result) Dismissed(f Finding) bool {
	return r.dismissed[r.Check.Ref(f)]
}

// What a repair of a finding came to
type Repaired struct {
	// The finding, as Check.Ref names it
	Finding string
	// What the repair said it did
	Said string
	// Why it failed, nil when it did what it was asked
	Err error
}

// What a run came to, counted over the findings of the checks that ran, those the person dismissed counted apart
type Summary struct {
	Checks                          int
	Good, Notes, Warnings, Failures int
	// Repairs that did what they were asked, and those that failed
	Repaired, Unrepaired int
	Dismissed            int
	// Findings still wrong that a repair can mend
	Repairable int
	// What the person does about what is still wrong, each once, in the order of the report
	Fixes []string
	Took  time.Duration
}

// Checks of the profile a run of the ask runs, in the order the report shows them: by area, by place in the area and by name. An error
// the person reads for a word that names nothing the doctor checks, or a finding of no check
func (d *Doctor) Plan(cfg *config.Config, ask Ask) ([]Check, error) {
	all := d.all(cfg)
	if ask.Finding != "" {
		name, key, _ := strings.Cut(ask.Finding, "/")
		for _, check := range all {
			if check.Name == name && key != "" {
				return []Check{check}, nil
			}
		}
		return nil, fmt.Errorf("No check of the doctor is named %s, so nothing was repaired. A finding is named by its check and its own name "+
			"after a slash, as the report shows it.", strs.Typed(name))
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
			return nil, fmt.Errorf("Nothing the doctor checks is named %s. Name an area (%s), a check, or the feature a check starts with.",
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

// Whether the word picks the check: its area by name or title, its name, or the start of its name before a dot
func picks(word string, check Check) bool {
	return word == string(check.Area) || word == strings.ToLower(check.Area.Title()) || word == check.Name ||
		strings.HasPrefix(check.Name, word+".")
}

// Runs the checks of the profile the ask picks, at most so many at once as the settings allow, telling each result as its check finishes,
// one at a time; answers what the run came to once every check finished. A run whose context ended answers what finished before and the
// context's error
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

// Counts the result in the summary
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

// Runs one check, repairs what it found when the ask wants it, runs it again after its repairs, and says what came of it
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

// Longest the check may take: its own limit, else the setting of its reach
func (d *Doctor) limit(cfg *config.Config, check Check) time.Duration {
	switch {
	case check.Limit > 0:
		return check.Limit
	case check.Reach == Live:
		return cfg.GetDuration(doctorconfig.LiveTimeout)
	}
	return cfg.GetDuration(doctorconfig.Timeout)
}

// What a call of a check or a repair answered, or why it gave none
type answer struct {
	findings []Finding
	said     string
	err      error
	// What it panicked with, nil when it did not
	broke any
}

// Calls the function in a goroutine of its own and waits for it until the context ends: the answer, or the context's end with nothing
// from the call, whose late answer is dropped. A panic is answered as broke, its stack in the log
func await(ctx context.Context, what string, call func() answer) (answer, bool) {
	done := make(chan answer, 1)
	go func() {
		defer func() {
			if broke := recover(); broke != nil {
				log.Error().Str("of", what).Str("panic", fmt.Sprint(broke)).Str("stack", string(debug.Stack())).
					Msg("A check or a repair of the doctor broke")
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

// Findings of one run of the check under its deadline. A check that broke, failed, outlived its deadline or was stopped as the run ended
// says so as a finding of its own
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
		return []Finding{{Status: Note, Text: "The check was stopped before it finished", Key: "stopped"}}
	case !ok || late && got.err != nil:
		return []Finding{{Status: Warn, Text: "The check took longer than " + strs.Span(limit) + " and was stopped", Key: "late",
			Fix: "Run the check again. If it takes as long every time, give checks more time in the settings of the doctor."}}
	case got.broke != nil:
		return []Finding{{Status: Fail, Text: "The check broke", Detail: strs.Line(fmt.Sprint(got.broke)), Key: "broke",
			Fix: "This is a mistake of icebath. The log says where it happened."}}
	case got.err != nil:
		return []Finding{{Status: Warn, Text: "The check could not finish", Detail: Said(got.err), Key: "failed"}}
	}
	return got.findings
}

// Repairs the finding under the time a repair may take, one repair at a time across every run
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
		return Repaired{Finding: ref, Err: errors.New("The repair was stopped before it finished.")}
	case !ok:
		return Repaired{Finding: ref, Err: fmt.Errorf("The repair took longer than %s and was let go.", strs.Span(limit))}
	case got.broke != nil:
		return Repaired{Finding: ref, Err: fmt.Errorf("The repair broke: %v. This is a mistake of icebath.", got.broke)}
	}
	return Repaired{Finding: ref, Said: strs.Full(got.said), Err: got.err}
}

// Dismisses the finding the ref names for the profile of the settings, so the doctor no longer counts it, or takes the dismissal back. An
// error the person reads for a ref that names no check, or a finding that is not dismissed to restore
func (d *Doctor) Dismiss(cfg *config.Config, ref string, restore bool) error {
	ref = strings.TrimSpace(ref)
	name, key, ok := strings.Cut(ref, "/")
	if !ok || strings.TrimSpace(key) == "" {
		return errors.New("A finding is named by its check and its own name after a slash, as the report shows it, such as " +
			"sessions.store/index.")
	}
	if !slices.ContainsFunc(d.all(cfg), func(check Check) bool { return check.Name == name }) {
		return fmt.Errorf("No check of the doctor is named %s.", strs.Typed(name))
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
