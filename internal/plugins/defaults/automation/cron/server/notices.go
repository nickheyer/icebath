package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Unserved warns that no icebath schedules the profile, so saved jobs do not run yet. plural words it for a list of jobs.
func Unserved(plural bool) string {
	subject := "This job is saved"
	if plural {
		subject = "These jobs are saved"
	}
	return subject + " but will not run until an icebath schedules this profile. Start icebath, or use the profile from your icebath " +
		"client."
}

// LocalOnly says that a job saves its output without telling anyone.
const LocalOnly = "This job only saves its output on this computer, so nobody is told when it runs. Set its delivery to a chat, notice, " +
	"or the inbox to hear from it."

// Notices returns the warnings about a job just saved: results that stay local although nobody asked for that, a job created paused, and
// a profile no icebath schedules. asked is the delivery the save named, empty when it named none.
func (s *Scheduler) Notices(cfg *config.Config, job *Job, asked string, created bool) []string {
	var out []string
	if job.Deliver == runner.Local && !strings.EqualFold(strings.TrimSpace(asked), runner.Local) {
		out = append(out, LocalOnly)
	}
	if created && !job.Enabled {
		out = append(out, pausing.CreatedNotice)
	}
	if job.Runnable() && !s.Scheduled(cfg) {
		out = append(out, Unserved(false))
	}
	return out
}

// botTarget is the delivery target kind of a bot's Bot Session, where a delivered result wakes that bot.
const botTarget = "bot-chat"

// DeliverNotes explains how a job's delivery targets behave where the target does not say: "all" is resolved each time a result is
// delivered, a result delivered to another bot's Bot Session wakes that bot, and a chat address without a thread posts into the chat
// itself on chat apps with threads or topics.
func (s *Scheduler) DeliverNotes(cfg *config.Config, deliver string) []string {
	chats := map[string]bool{}
	for _, target := range s.host.Targets(cfg) {
		chats[target.Kind] = target.Chat != nil
	}
	var notes []string
	threadless, bot := false, false
	for _, address := range runner.Split(deliver) {
		kind, rest, _ := strings.Cut(address, ":")
		rest = strings.TrimSpace(rest)
		switch {
		case address == runner.All:
			notes = append(notes, "Delivering to all is resolved each time a result is delivered, so chats that get a home chat later are "+
				"reached too.")
		case kind == botTarget && rest != "" && !bot:
			bot = true
			notes = append(notes, "Each result delivered to another bot's Bot Session wakes that bot, which costs it an agent run.")
		case chats[kind] && rest != "" && !strings.Contains(rest, ":") && !strings.HasPrefix(rest, "#") && !threadless:
			threadless = true
			notes = append(notes, fmt.Sprintf("Delivery target %s names no thread, so on chat apps with threads or topics the result is "+
				"posted in the chat itself, not in a topic.", address))
		}
	}
	return notes
}

// Scheduled reports whether the profile's jobs are checked: by an icebath holding its schedules, or by an external scheduler.
func (s *Scheduler) Scheduled(cfg *config.Config) bool {
	if clock, _ := s.Clock(cfg); !clock.Inside {
		return true
	}
	return s.Served(cfg)
}

// Unscheduled returns the warning that none of jobs will run because no icebath schedules the profile, or empty when they are served or
// none is enabled.
func (s *Scheduler) Unscheduled(cfg *config.Config, jobs []*Job) string {
	if !slices.ContainsFunc(jobs, (*Job).Runnable) || s.Scheduled(cfg) {
		return ""
	}
	return Unserved(true)
}

// CreatorDeliver resolves the delivery a scheduled run asks for when it creates or edits a job. The run's session ends with the run, so
// "origin" becomes the targets of the job that started the run, with its own "origin" resolved to its creating chat, or local when it has
// none. An omitted delivery is resolved the same way when fill is set, as on create. Other targets pass through unchanged.
func (s *Scheduler) CreatorDeliver(ctx context.Context, cfg *config.Config, session string, asked *string, fill bool) *string {
	if asked == nil && !fill {
		return nil
	}
	creator := func() []string {
		attempt, ok, err := s.host.RunOf(ctx, cfg, session)
		if err != nil || !ok || attempt.Source != Source {
			return []string{runner.Local}
		}
		jobs, err := storeOf(cfg).Load()
		if err != nil {
			return []string{runner.Local}
		}
		job, err := Find(jobs, attempt.Origin)
		if err != nil {
			return []string{runner.Local}
		}
		var out []string
		for _, address := range runner.Split(job.Deliver) {
			if address == runner.FromOrigin {
				if job.Origin == nil {
					continue
				}
				if address = s.host.Address(*job.Origin); address == "" {
					continue
				}
			}
			out = append(out, address)
		}
		if len(out) == 0 {
			return []string{runner.Local}
		}
		return out
	}
	if asked == nil || strings.TrimSpace(*asked) == "" {
		resolved := strings.Join(creator(), ",")
		return &resolved
	}
	var out []string
	for _, address := range runner.Split(*asked) {
		parts := []string{address}
		if strings.EqualFold(address, runner.FromOrigin) {
			parts = creator()
		}
		for _, part := range parts {
			if !slices.Contains(out, part) {
				out = append(out, part)
			}
		}
	}
	resolved := strings.Join(out, ",")
	return &resolved
}

// CreatorLimits returns the chat user and tool surface that bind the scheduled run session (from the running snapshot if fired in this
// process, else Job.Author on disk), so a job or manual run that run starts keeps them, or nil when session is no job's run or carries
// none. asked is the session of the chat that decides whether that user may still start runs, which such a job or run keeps too.
func (s *Scheduler) CreatorLimits(ctx context.Context, cfg *config.Config, session string) (creator *tools.Author, place, asked string) {
	attempt, ok, err := s.host.RunOf(ctx, cfg, session)
	if err != nil || !ok || attempt.Source != Source {
		return nil, "", ""
	}
	if snapshot, ok := s.recall(attempt.Run); ok {
		if snapshot.author == nil {
			return nil, "", ""
		}
		author := *snapshot.author
		return &author, snapshot.place, snapshot.asked
	}
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return nil, "", ""
	}
	job, err := Find(jobs, attempt.Origin)
	if err != nil || job.Author == nil {
		return nil, "", ""
	}
	author := *job.Author
	return &author, job.Place, job.asked()
}

// Named is a job an extension ensures by name.
type Named struct {
	ID, Name, Prompt, Schedule string
	// Repeat is the runs before the job ends, or 0 to repeat without end.
	Repeat   int
	Deliver  string
	Toolsets []string
	Enabled  bool
}

// AmbiguousName reports a job name more than one stored job carries.
type AmbiguousName struct {
	Name string
	IDs  []string
}

func (e *AmbiguousName) Error() string {
	return fmt.Sprintf("%d jobs are named %q (%s), so none was created. Rename or delete the extra jobs first.", len(e.IDs), e.Name,
		strings.Join(e.IDs, ", "))
}

// EnsureNamed returns cfg's job named exactly want.Name, counting paused ones, creating and scheduling it when none exists, and reports
// whether it created it. An existing enabled job has its trigger registered with the active scheduler again and is returned as stored, its
// prompt and schedule untouched. Two or more jobs with the name return *AmbiguousName and create nothing. A failed registration returns
// its error with the saved job.
func (s *Scheduler) EnsureNamed(ctx context.Context, cfg *config.Config, want Named) (Named, bool, error) {
	name := strings.TrimSpace(want.Name)
	if name == "" {
		return Named{}, false, errors.New("A job name is required.")
	}
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return Named{}, false, err
	}
	var matches []*Job
	for _, job := range jobs {
		if job.Name == name {
			matches = append(matches, job)
		}
	}
	switch len(matches) {
	case 0:
	case 1:
		job := matches[0]
		if job.Runnable() {
			return namedOf(job), false, s.register(ctx, cfg, job)
		}
		return namedOf(job), false, nil
	default:
		ids := make([]string, len(matches))
		for i, job := range matches {
			ids[i] = job.ID
		}
		return Named{}, false, &AmbiguousName{Name: name, IDs: ids}
	}
	spec := Spec{Name: &name, Prompt: &want.Prompt, Schedule: &want.Schedule}
	if want.Repeat > 0 {
		spec.Repeat = &want.Repeat
	}
	if deliver := strings.TrimSpace(want.Deliver); deliver != "" {
		spec.Deliver = &deliver
	}
	if want.Toolsets != nil {
		toolsets := slices.Clone(want.Toolsets)
		spec.Toolsets = &toolsets
	}
	job, err := s.Create(ctx, cfg, spec)
	if job == nil {
		return Named{}, false, err
	}
	return namedOf(job), true, err
}

// namedOf converts a job into its extension form.
func namedOf(job *Job) Named {
	out := Named{ID: job.ID, Name: job.Name, Prompt: job.Prompt, Schedule: job.Schedule.Display, Deliver: job.Deliver, Enabled: job.Runnable()}
	if job.Repeat.Times != nil {
		out.Repeat = *job.Repeat.Times
	}
	if job.EnabledToolsets != nil {
		out.Toolsets = slices.Clone(*job.EnabledToolsets)
	}
	return out
}

// Apps returns the chat apps a job delivers to, lower-cased, in order and without repeats, never naming chats. With job set it previews
// the stored job's targets. With job empty it answers for the scheduled run whose session is session, from that run's delivery settings
// as they were when it fired when this icebath runs it. found is false for an unknown job, or a session that is no scheduled run.
func (s *Scheduler) Apps(ctx context.Context, cfg *config.Config, job, session string) ([]string, bool, error) {
	addresses := ""
	var origin *runner.Origin
	if job == "" {
		attempt, ok, err := s.host.RunOf(ctx, cfg, session)
		if err != nil || !ok || attempt.Source != Source {
			return nil, false, err
		}
		job = attempt.Origin
		addresses = s.host.Promised(session)
		// A run this process fired answers from the job as it fired, even once the job is edited or deleted mid-run.
		if snapshot, ok := s.recall(attempt.Run); ok {
			origin = snapshot.origin
			addresses = cmp.Or(addresses, snapshot.deliver, runner.Local)
			return s.apps(ctx, cfg, addresses, origin), true, nil
		}
	}
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return nil, false, err
	}
	found := slices.IndexFunc(jobs, func(j *Job) bool { return j.ID == job })
	if found < 0 {
		return nil, false, nil
	}
	stored := jobs[found]
	origin = stored.Origin
	if addresses == "" {
		addresses = cmp.Or(stored.Deliver, runner.Local)
	}
	return s.apps(ctx, cfg, addresses, origin), true, nil
}

// launched is a job's delivery settings and caller limits as they were when this process fired it.
type launched struct {
	deliver string
	origin  *runner.Origin
	author  *tools.Author
	place   string
	// asked is the session of the chat that decides whether author may still start runs.
	asked string
}

// remember records snapshot for run, and returns runs with run added so the caller forgets it once the job's run ends.
func (s *Scheduler) remember(runs []string, run string, snapshot launched) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.firing[run] = snapshot
	return append(runs, run)
}

// forgetRuns forgets the snapshots of runs that ended.
func (s *Scheduler) forgetRuns(runs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range runs {
		delete(s.firing, run)
	}
}

// recall returns the snapshot this process recorded when it fired run.
func (s *Scheduler) recall(run string) (launched, bool) {
	if run == "" {
		return launched{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, ok := s.firing[run]
	return snapshot, ok
}

// apps returns the chat apps addresses reach for cfg's profile, reading an origin address from origin.
func (s *Scheduler) apps(ctx context.Context, cfg *config.Config, addresses string, origin *runner.Origin) []string {
	targets := s.host.Targets(cfg)
	apps := map[string]bool{}
	for _, t := range targets {
		if t.Home || t.Chat != nil {
			apps[t.Kind] = true
		}
	}
	var out []string
	add := func(app string) {
		if app = strings.ToLower(strings.TrimSpace(app)); apps[app] && !slices.Contains(out, app) {
			out = append(out, app)
		}
	}
	sessionApp := func(id string) {
		store, err := s.host.Store(cfg)
		if err != nil || id == "" {
			return
		}
		if found, err := store.Get(ctx, id); err == nil {
			add(found.GetSource())
		}
	}
	for _, address := range runner.Split(addresses) {
		kind, rest, _ := strings.Cut(address, ":")
		switch kind {
		case runner.FromOrigin:
			if origin != nil {
				sessionApp(origin.Session)
			}
		case "session":
			sessionApp(rest)
		case runner.All:
			for _, t := range targets {
				if t.Home && (t.Check == nil || t.Check(cfg, "") == nil) {
					add(t.Kind)
				}
			}
		default:
			add(kind)
		}
	}
	return out
}
