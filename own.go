package icebath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Own holds the facts only a client program can see, which belong in the server's report all the same: its own doctor checks and its own
// status report sections. Every doctor run, /doctor and status report the server makes for the client's window asks the client for
// them, merges them with the server's own in order, and sends a repair of one of the client's findings back to the client.
type Own struct {
	// Checks are the client's own doctor checks
	Checks []Check
	// Sections builds the client's own status report sections for one report. Nil contributes none
	Sections func(ctx context.Context, ask Asked) ([]Section, error)
}

// FindingStatus is how severe a finding is.
type FindingStatus int

// Statuses of a finding.
const (
	// FindingGood says the check passed.
	FindingGood FindingStatus = iota + 1
	// FindingNote is a fact worth knowing, such as a version, a path or an optional feature left off.
	FindingNote
	// FindingWarn is a problem a feature works around, or a feature that works in part.
	FindingWarn
	// FindingFail is a problem that keeps a feature that is on from working.
	FindingFail
)

// CheckReach is what a check reaches when it runs.
type CheckReach int

// Reaches of a check.
const (
	// CheckLocal reads this computer only.
	CheckLocal CheckReach = iota
	// CheckOnline makes light read-only network calls, and an offline run leaves it out.
	CheckOnline
	// CheckLive makes calls that may cost money or time, and runs only when live checks are asked for.
	CheckLive
)

// Areas of the doctor report a check belongs to (Check.Area).
const (
	// AreaInstall is the icebath installation: the program, its version and its updates.
	AreaInstall = string(doctor.AreaInstall)
	// AreaSystem is this computer: its system, permissions, certificates and disk.
	AreaSystem = string(doctor.AreaSystem)
	// AreaSettings is the settings files and their values.
	AreaSettings = string(doctor.AreaSettings)
	// AreaStorage is the profile folders, session stores, caches and backups.
	AreaStorage = string(doctor.AreaStorage)
	// AreaModels is the providers, keys, sign-ins and models.
	AreaModels = string(doctor.AreaModels)
	// AreaNetwork is connectivity, proxies and peers.
	AreaNetwork = string(doctor.AreaNetwork)
	// AreaTools is the agent's tools: terminals, sandboxes, the browser and computer use.
	AreaTools = string(doctor.AreaTools)
	// AreaPrograms is the packages and the programs icebath manages.
	AreaPrograms = string(doctor.AreaPrograms)
	// AreaVoice is speech, recognizers and wake words.
	AreaVoice = string(doctor.AreaVoice)
	// AreaChats is the chat apps and their bots.
	AreaChats = string(doctor.AreaChats)
	// AreaAutomation is scheduled jobs, runs, webhooks and loops.
	AreaAutomation = string(doctor.AreaAutomation)
	// AreaExtensions is MCP servers, skills, extensions, hooks and memory services.
	AreaExtensions = string(doctor.AreaExtensions)
	// AreaSafety is approvals, secret stores and the vault.
	AreaSafety = string(doctor.AreaSafety)
	// AreaProfiles is the other profiles on this computer.
	AreaProfiles = string(doctor.AreaProfiles)
)

// Check is one doctor check the client runs in its own process.
type Check struct {
	// Name is unique among the server's checks: dot-separated segments that start with a lowercase feature segment, such as
	// notes.notifications. The server refuses a check named like one of its own, and says so in a failing finding
	Name string
	// Title heads the check's findings
	Title string
	// Area is one of the Area constants
	Area string
	// Order places the check within its area, lowest first
	Order int
	// Reach says what the check reaches when it runs
	Reach CheckReach
	// Run checks for the profile named and returns its findings. An error is reported as a failed check. Run stops when ctx ends, which
	// happens at the server's time limit for one check
	Run func(ctx context.Context, profile string) ([]Finding, error)
}

// Finding is one result of a check.
type Finding struct {
	// Status says how severe the finding is
	Status FindingStatus
	// Text is a one-line summary in sentence case without a trailing period
	Text string
	// Detail is what goes beside the text: a path, a version or a count
	Detail string
	// Fix says what to do, in sentences, and is empty when nothing needs doing
	Fix string
	// Key names the finding within its check, so a repair or a dismissal finds it again. Empty takes Text
	Key string
	// Repair repairs what the finding reports and says what it did, nil when nothing repairs it. The server's doctor runs it when the
	// user asks for repairs, then runs the check again
	Repair func(ctx context.Context) (string, error)
}

// key returns the name of f within its check.
func (f Finding) key() string {
	return cmp.Or(f.Key, f.Text)
}

// Mark is how a status report row is doing.
type Mark int

// Marks of a row.
const (
	// MarkPlain is a fact: a version, a path or a count.
	MarkPlain Mark = iota
	// MarkGood is set up and working.
	MarkGood
	// MarkOff is not set up, or turned off.
	MarkOff
	// MarkWarn works with warnings.
	MarkWarn
	// MarkBad fails, or is set up wrong.
	MarkBad
)

// Row is one line of a status report section.
type Row struct {
	// Label is in sentence case, such as Notifications
	Label string
	// Value has no trailing period
	Value string
	// Mark says how the row is doing
	Mark Mark
	// Secret is a sensitive value, such as a key. The report shows its two ends in front of Value, or only that it is set when the
	// report is hidden, and masks it wherever else it appears in the section
	Secret string
	// Notes explain the row or say what to do
	Notes []string
	// Rows are child rows, such as the accounts of a provider
	Rows []Row
}

// Section is one section of the status report the client builds in its own process.
type Section struct {
	// Name identifies the section in a report filter, such as notes. A name the server's own sections use is refused
	Name string
	// Title heads the section
	Title string
	// Order places the section in the report, lowest first
	Order int
	// Rows are the section's lines, in order
	Rows []Row
}

// Depth is how much a status report shows.
type Depth int

// Depths of a report.
const (
	// DepthBrief is a compact overview with one or two lines per feature.
	DepthBrief Depth = iota
	// DepthFull shows every section from what this computer knows.
	DepthFull
	// DepthDeep adds live checks, such as whether a key a provider holds still works.
	DepthDeep
)

// Asked is the report a client builds its sections for.
type Asked struct {
	// Profile is the profile the report is for
	Profile string
	// Depth is how much the report shows
	Depth Depth
	// Section names the one section the report shows, empty for every section
	Section string
	// Hidden masks secrets completely, as a report pasted elsewhere does
	Hidden bool
}

// own returns the checks and sections the client contributes: those of ClientOptions.Own and of every Contribute still in force.
func (c *Client) own() Own {
	c.mu.Lock()
	defer c.mu.Unlock()
	merged := Own{Checks: slices.Clone(c.opts.Own.Checks)}
	var builds []func(ctx context.Context, ask Asked) ([]Section, error)
	if c.opts.Own.Sections != nil {
		builds = append(builds, c.opts.Own.Sections)
	}
	for _, n := range slices.Sorted(maps.Keys(c.owns)) {
		merged.Checks = append(merged.Checks, c.owns[n].Checks...)
		if sections := c.owns[n].Sections; sections != nil {
			builds = append(builds, sections)
		}
	}
	switch len(builds) {
	case 0:
	case 1:
		merged.Sections = builds[0]
	default:
		merged.Sections = func(ctx context.Context, ask Asked) ([]Section, error) {
			var all []Section
			var errs []error
			for _, build := range builds {
				sections, err := build(ctx, ask)
				all = append(all, sections...)
				errs = append(errs, err)
			}
			return all, errors.Join(errs...)
		}
	}
	return merged
}

// answers returns how the client answers the doctor and status asks of t's server with its own checks and sections.
func (c *Client) answers(t *target) client.Answers {
	own := c.own()
	var a client.Answers
	if len(own.Checks) > 0 {
		a.Doctor = own.doctor
	}
	if own.Sections != nil {
		a.Status = own.status
	}
	if t.embedded != nil {
		a.AwaitDoctor, a.AwaitStatus = t.embedded.AwaitDoctor, t.embedded.AwaitStatus
	}
	return a
}

// Contribute adds own to the checks and sections the client contributes, for a program that has them only once the client runs: it
// declares the window again, so the server sends the doctor and status asks, and answers them with own from then on. stop takes own
// back out and declares the window again.
func (c *Client) Contribute(own Own) (stop func(), err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	n := c.owned
	c.owned++
	c.owns[n] = own
	c.mu.Unlock()
	if _, err := c.Hello(c.life, Cursors{}); err != nil {
		c.mu.Lock()
		delete(c.owns, n)
		c.mu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.owns, n)
			c.mu.Unlock()
			// A client that closed meanwhile declares nothing again.
			c.Hello(c.life, Cursors{})
		})
	}, nil
}

// doctorReach returns r as the doctor's own reach.
func (r CheckReach) doctorReach() doctor.Reach {
	switch r {
	case CheckOnline:
		return doctor.Online
	case CheckLive:
		return doctor.Live
	}
	return doctor.Local
}

// said returns r as the doctor's message names it.
func (r CheckReach) said() doctorv1.Reach {
	switch r {
	case CheckOnline:
		return doctorv1.Reach_REACH_ONLINE
	case CheckLive:
		return doctorv1.Reach_REACH_LIVE
	}
	return doctorv1.Reach_REACH_LOCAL
}

// said returns s as the doctor's message names it. A status the doctor does not know is a note.
func (s FindingStatus) said() doctorv1.Status {
	switch s {
	case FindingGood:
		return doctorv1.Status_STATUS_GOOD
	case FindingWarn:
		return doctorv1.Status_STATUS_WARN
	case FindingFail:
		return doctorv1.Status_STATUS_FAIL
	}
	return doctorv1.Status_STATUS_NOTE
}

// said returns m as the status message names it.
func (m Mark) said() statusv1.Mark {
	switch m {
	case MarkGood:
		return statusv1.Mark_MARK_GOOD
	case MarkOff:
		return statusv1.Mark_MARK_OFF
	case MarkWarn:
		return statusv1.Mark_MARK_WARN
	case MarkBad:
		return statusv1.Mark_MARK_BAD
	}
	return statusv1.Mark_MARK_UNSPECIFIED
}

// depthOf returns the depth of a report a status ask names.
func depthOf(depth statusv1.Depth) Depth {
	switch depth {
	case statusv1.Depth_DEPTH_FULL:
		return DepthFull
	case statusv1.Depth_DEPTH_DEEP:
		return DepthDeep
	}
	return DepthBrief
}

// plan returns the checks of o that ask selects, in report order: the areas, names and name prefixes it filters by, live checks only when
// it asks for them or names them, network checks only when it is not offline, and the one check of the finding it repairs.
func (o Own) plan(run *doctorv1.RunRequest) ([]Check, error) {
	byName := map[string]Check{}
	var all []doctor.Check
	for _, check := range o.Checks {
		if _, taken := byName[check.Name]; taken {
			// A second check of the same name goes to the server too, which refuses it with the reason.
			continue
		}
		byName[check.Name] = check
		all = append(all, doctor.Check{Name: check.Name, Title: check.Title, Area: doctor.Area(check.Area), Order: check.Order,
			Reach: check.Reach.doctorReach(), Client: true})
	}
	picked, err := doctor.Pick(all, doctor.Ask{Only: run.GetOnly(), Live: run.GetLive(), Offline: run.GetOffline(), Repair: run.GetRepair(),
		Finding: run.GetFinding(), Client: true})
	if err != nil {
		return nil, err
	}
	plan := make([]Check, 0, len(picked))
	for _, check := range picked {
		plan = append(plan, byName[check.Name])
	}
	return plan, nil
}

// checked returns check as the doctor's message names it.
func checked(check Check) *doctorv1.Check {
	return &doctorv1.Check{Name: check.Name, Title: check.Title, Area: check.Area, Reach: check.Reach.said(), Client: true,
		Order: int32(check.Order)}
}

// doctor answers one doctor ask of the server: the plan of the client's checks the ask selects, and unless it asks for the plan only,
// the result of each, with the repairs it asks for made before the check runs again.
func (o Own) doctor(ctx context.Context, ask *doctorv1.Ask) *doctorv1.AnswerRequest {
	run := ask.GetRun()
	plan, err := o.plan(run)
	if err != nil {
		return &doctorv1.AnswerRequest{Error: strs.Full(err.Error())}
	}
	answer := &doctorv1.AnswerRequest{Plan: &doctorv1.ChecksResponse{}}
	for _, area := range doctor.Areas() {
		answer.Plan.Areas = append(answer.Plan.Areas, &doctorv1.Area{Id: string(area.ID), Title: area.Title})
	}
	for _, check := range plan {
		answer.Plan.Checks = append(answer.Plan.Checks, checked(check))
	}
	if ask.GetPlanOnly() {
		return answer
	}
	for _, check := range plan {
		answer.Results = append(answer.Results, o.ran(ctx, ask, check))
	}
	return answer
}

// ran runs check for ask under the server's time limit of its reach, makes the repairs ask asks for, and returns its result.
func (o Own) ran(ctx context.Context, ask *doctorv1.Ask, check Check) *doctorv1.Result {
	started := time.Now()
	run := ask.GetRun()
	limit, setting := ask.GetTimeout().AsDuration(), "doctor.timeout"
	if check.Reach == CheckLive {
		limit, setting = ask.GetLiveTimeout().AsDuration(), "doctor.live_timeout"
	}
	findings := attempt(ctx, check, run.GetProfile(), limit, setting)
	result := &doctorv1.Result{Check: checked(check)}
	if run.GetRepair() || run.GetFinding() != "" {
		for _, finding := range findings {
			ref := check.Name + "/" + finding.key()
			if finding.Repair == nil || finding.Status == FindingGood || run.GetFinding() != "" && run.GetFinding() != ref {
				continue
			}
			result.Repairs = append(result.Repairs, repaired(ctx, ref, finding, ask.GetRepairTimeout().AsDuration()))
		}
		if len(result.Repairs) > 0 && ctx.Err() == nil {
			findings = attempt(ctx, check, run.GetProfile(), limit, setting)
		}
	}
	for _, finding := range findings {
		result.Findings = append(result.Findings, &doctorv1.Finding{Status: finding.Status.said(), Text: finding.Text,
			Detail: finding.Detail, Fix: finding.Fix, Repairable: finding.Repair != nil && finding.Status != FindingGood,
			Ref: check.Name + "/" + finding.key()})
	}
	result.Took = time.Since(started).Milliseconds()
	return result
}

// outcome is what a check or a repair returned, or the value it panicked with.
type outcome struct {
	findings []Finding
	said     string
	err      error
	broke    any
}

// within runs call with panic recovery until it returns or ctx ends, and reports whether it returned.
func within(ctx context.Context, call func() outcome) (outcome, bool) {
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if broke := recover(); broke != nil {
				done <- outcome{broke: broke}
			}
		}()
		done <- call()
	}()
	select {
	case got := <-done:
		return got, true
	case <-ctx.Done():
		return outcome{}, false
	}
}

// bounded returns ctx ended after limit as well, or ctx itself for no limit, and what releases it.
func bounded(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, limit)
}

// attempt runs check for profile under limit, which setting raises, and turns a timeout, a stop, a panic and an error into findings.
func attempt(ctx context.Context, check Check, profile string, limit time.Duration, setting string) []Finding {
	if check.Run == nil {
		return []Finding{{Status: FindingFail, Text: "Check has nothing to run", Key: "broke",
			Fix: "This is a bug in the client program. Report it to its makers."}}
	}
	ctx2, cancel := bounded(ctx, limit)
	defer cancel()
	got, ok := within(ctx2, func() outcome {
		findings, err := check.Run(ctx2, profile)
		return outcome{findings: findings, err: err}
	})
	late := limit > 0 && errors.Is(ctx2.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	switch {
	case ctx.Err() != nil:
		return []Finding{{Status: FindingNote, Text: "Check stopped before completion", Key: "stopped"}}
	case !ok || late && got.err != nil:
		return []Finding{{Status: FindingWarn, Text: "Check timed out after " + strs.Span(limit), Key: "late",
			Fix: "Run the check again. If it remains slow, raise the " + setting + " setting."}}
	case got.broke != nil:
		return []Finding{{Status: FindingFail, Text: "Check panicked", Detail: strs.Line(fmt.Sprint(got.broke)), Key: "broke",
			Fix: "This is a bug in the client program. Report it to its makers."}}
	case got.err != nil:
		return []Finding{{Status: FindingWarn, Text: "Check failed", Detail: doctor.Said(got.err), Key: "failed"}}
	}
	return got.findings
}

// repaired runs the repair of finding ref under limit and says how it went.
func repaired(ctx context.Context, ref string, finding Finding, limit time.Duration) *doctorv1.Repair {
	ctx2, cancel := bounded(ctx, limit)
	defer cancel()
	got, ok := within(ctx2, func() outcome {
		said, err := finding.Repair(ctx2)
		return outcome{said: said, err: err}
	})
	repair := &doctorv1.Repair{Ref: ref}
	switch {
	case ctx.Err() != nil:
		repair.Error = "Repair was canceled before completion."
	case !ok:
		repair.Error = "Repair timed out after " + strs.Span(limit) + "."
	case got.broke != nil:
		repair.Error = fmt.Sprintf("Repair panicked: %v. This is a bug in the client program.", got.broke)
	case got.err != nil:
		repair.Said, repair.Error = strs.Full(got.said), strs.Full(got.err.Error())
	default:
		repair.Said = strs.Full(got.said)
	}
	return repair
}

// status answers one status ask of the server: the client's own sections for the report it asks about, with their secrets masked, and
// the counts of the sections the client could not build.
func (o Own) status(ctx context.Context, ask *statusv1.Ask) *statusv1.AnswerRequest {
	report := ask.GetReport()
	asked := Asked{Profile: report.GetProfile(), Depth: depthOf(report.GetDepth()), Section: report.GetSection(), Hidden: report.GetHidden()}
	limit := ask.GetLimit().AsDuration()
	// The answer travels back within the time the server waits, so the sections are built in nine tenths of it.
	limit -= limit / 10
	ctx2, cancel := bounded(ctx, limit)
	defer cancel()
	type built struct {
		sections []Section
		err      error
		broke    any
	}
	done := make(chan built, 1)
	go func() {
		defer func() {
			if broke := recover(); broke != nil {
				done <- built{broke: broke}
			}
		}()
		sections, err := o.Sections(ctx2, asked)
		done <- built{sections: sections, err: err}
	}()
	var got built
	select {
	case got = <-done:
	case <-ctx2.Done():
		// The sections took longer than the report waits, which the report counts as one late section.
		return &statusv1.AnswerRequest{Late: 1}
	}
	switch {
	case got.broke != nil:
		return &statusv1.AnswerRequest{Error: fmt.Sprintf("This client's status sections panicked: %v.", got.broke)}
	case got.err != nil && len(got.sections) == 0:
		return &statusv1.AnswerRequest{Error: strs.Full(got.err.Error())}
	}
	answer := &statusv1.AnswerRequest{}
	if got.err != nil {
		// Sections built beside a failed one still reach the report, which counts the failure as one broken section.
		answer.Broken = 1
	}
	secrets := secretsOf(got.sections)
	for _, section := range got.sections {
		if asked.Section != "" && section.Name != asked.Section {
			continue
		}
		answer.Sections = append(answer.Sections, &statusv1.Section{Name: section.Name, Title: section.Title, Order: int32(section.Order),
			Rows: rowsOf(section.Rows, asked.Hidden, secrets), Client: true})
	}
	return answer
}

// secretsOf returns the secrets the rows of sections carry, long enough to mask, longest first, so a whole value is masked before a
// shorter value inside it.
func secretsOf(sections []Section) []string {
	var secrets []string
	var collect func(rows []Row)
	collect = func(rows []Row) {
		for _, row := range rows {
			if value := strings.TrimSpace(row.Secret); utf8.RuneCountInString(value) >= redact.Least && !slices.Contains(secrets, value) {
				secrets = append(secrets, value)
			}
			collect(row.Rows)
		}
	}
	for _, section := range sections {
		collect(section.Rows)
	}
	slices.SortFunc(secrets, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b))
	})
	return secrets
}

// rowsOf returns rows as the report's message carries them: each secret shown by its two ends in front of the value, or as Set when
// the report is hidden, and masked wherever else it appears.
func rowsOf(rows []Row, hidden bool, secrets []string) []*statusv1.Row {
	out := make([]*statusv1.Row, 0, len(rows))
	for _, row := range rows {
		value := row.Value
		if row.Secret != "" {
			said := "Set"
			if !hidden {
				said = redact.Short(row.Secret)
			}
			value = said
			if row.Value != "" {
				value = said + ", " + row.Value
			}
		}
		notes := make([]string, len(row.Notes))
		for i, note := range row.Notes {
			notes[i] = masked(note, hidden, secrets)
		}
		out = append(out, &statusv1.Row{Label: masked(row.Label, hidden, secrets), Value: masked(value, hidden, secrets),
			Mark: row.Mark.said(), Notes: notes, Rows: rowsOf(row.Rows, hidden, secrets)})
	}
	return out
}

// masked returns text with every secret masked: completely in a hidden report, and by its two ends otherwise, with any other value that
// looks like a credential masked too.
func masked(text string, hidden bool, secrets []string) string {
	if text == "" {
		return ""
	}
	if hidden {
		return redact.Shared(text, secrets...)
	}
	for _, value := range secrets {
		text = strings.ReplaceAll(text, value, redact.Short(value))
	}
	return redact.Text("", text, redact.Mode{Force: true})
}
