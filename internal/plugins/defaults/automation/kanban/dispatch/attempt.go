package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// attempt tracks one task execution attempt: its board store, run record, session, and cancellation controls.
type attempt struct {
	dispatcher *Dispatcher
	store      *board.Store
	// Board slug and unique dispatcher key for this attempt.
	slug, key string
	// Claimed task with prepared workspace, and the run created for this claim.
	task board.Task
	run  board.Run
	// Skills loaded per turn and config for the assignee profile.
	skills []string
	config *config.Config
	// Turn origin and attempt metadata stored on each turn's context.
	origin string
	within board.Attempt
	// Canceled when this attempt stops or icebath shuts down. quiet writes board updates without aborting on shutdown.
	ctx    context.Context
	cancel context.CancelFunc
	quiet  context.Context
	// Closed once the attempt releases its lock and unregisters from the dispatcher.
	done chan struct{}
	// Initial prompt, retry count, judged goal turns, and whether a goal-mode worker was asked to finish.
	first     message
	retries   int
	turns     int
	finalized bool

	mu sync.Mutex
	// Active session ID (empty until created) and the last session ID bound to the run.
	session, bound string
	// Number of times this run resumed an earlier attempt's session.
	resumes int
	// Outcome to record once a halted turn finishes, and the cancellation reason.
	chosen *board.Ending
	why    string
	// Pending questions from the current turn, and the text of the worker's last reply.
	questions []string
	output    string
	// Highest task comment ID processed, plus unread comments queued for steering or the next turn.
	seen    int64
	waiting []board.Comment
	// Chat sender attributed to the current turn (task.By at send time), so comments changing attribution wait for the next turn.
	by tools.Author
	// Log steps dropped due to backpressure, and timestamp of the last recorded heartbeat.
	dropped int
	beaten  time.Time
}

// message holds a turn's agent prompt, optional transcript display text, and attached images.
type message struct {
	text, display string
	media         []*sessionsv1.Media
}

// Default turn limit for goal-mode tasks when GoalTurns is unset.
const goalTurns = 20

// begin constructs an attempt for a claimed task and run, tied to the host context.
func (d *Dispatcher) begin(store *board.Store, task board.Task, run board.Run, skills []string, cfg *config.Config) *attempt {
	slug := store.Slug()
	most := 0
	if task.Goal {
		most = cmp.Or(task.GoalTurns, goalTurns)
	}
	ctx, cancel := context.WithCancel(d.host.Context())
	return &attempt{dispatcher: d, store: store, slug: slug, key: key(slug, task.ID), task: task, run: run, skills: skills, config: cfg,
		origin: board.Origin(slug, task.ID, run.ID), within: board.Attempt{Board: slug, Task: task.ID, Run: run.ID, Claim: run.Claim,
			Profile: task.Assignee, Workspace: task.Workspace.Path, Branch: task.Workspace.Branch,
			Project: d.boards.ProjectName(task.Project), Kind: task.Workspace.Kind, Tenant: task.Tenant, Review: run.Lane == board.Review,
			Goal: task.Goal, Turns: most},
		ctx: ctx, cancel: cancel, quiet: context.WithoutCancel(ctx), done: make(chan struct{})}
}

// work runs the attempt turn loop until completion, handoff, halt, or timeout, recovering from dispatcher panics.
func (a *attempt) work() {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("board", a.slug).Str("task", a.task.ID).Str("error", fmt.Sprint(p)).
				Msg("Dispatcher panicked while running task attempt")
			words := panicWords(p)
			a.dispatcher.host.CancelOf(a.task.Assignee, board.Source, a.origin, words)
			a.settle(board.Ending{Outcome: board.OutcomeSpawnFailed, Error: words, Infrastructure: true})
		}
	}()
	first, err := a.opening()
	if err != nil {
		a.settle(board.Ending{Outcome: board.OutcomeSpawnFailed, Error: err.Error(), Infrastructure: true})
		return
	}
	a.first = first
	next := first
	for {
		if ending, stopped := a.halted(); stopped {
			a.settle(ending)
			return
		}
		limit, left := a.limit()
		if !left {
			a.settle(a.timedOut())
			return
		}
		ran, err := a.turn(next, limit)
		again := false
		if next, again = a.after(ran, err); !again {
			return
		}
	}
}

// opening builds the initial prompt, resuming an interrupted session if still valid or starting a fresh one with task images.
func (a *attempt) opening() (message, error) {
	comments, err := a.store.Comments(a.quiet, a.task.ID)
	if err != nil {
		return message{}, err
	}
	prior, resumable, err := a.store.Resumable(a.quiet, a.task.ID)
	if err != nil {
		return message{}, err
	}
	if resumable && prior.Profile == a.task.Assignee && a.kept(prior.Session) {
		a.mu.Lock()
		a.session, a.resumes = prior.Session, prior.Resumes+1
		for _, comment := range comments {
			a.seen = comment.ID
			if !comment.At.Before(prior.Ended) && a.heard(comment) {
				a.waiting = append(a.waiting, comment)
			}
		}
		a.mu.Unlock()
		if a.task.Goal {
			if a.turns, a.finalized = a.carried(prior); a.turns > 0 {
				a.log(fmt.Sprintf("Resuming from goal turn %d/%d of the session", a.turns, a.within.Turns))
			}
		}
		if err := a.store.Note(a.quiet, a.task.ID, a.run.ID, board.EventResumed, map[string]any{"session": prior.Session,
			"resumes": prior.Resumes + 1}, false); err != nil {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
				Msg("Failed to record session reuse on resumed attempt")
		}
		a.bind(prior.Session)
		return message{text: resumeText(a.task.ID), display: resumeDisplay(a.task.ID)}, nil
	}
	a.mu.Lock()
	for _, comment := range comments {
		a.seen = comment.ID
	}
	a.mu.Unlock()
	brief, err := a.store.Context(a.quiet, a.task.ID)
	if err != nil {
		return message{}, err
	}
	media, named := a.pictures()
	text := workText(brief, a.task.ID)
	if len(named) > 0 {
		text += "\n\n" + strings.Join(named, "\n")
	}
	return message{text: text, display: workDisplay(a.task), media: media}, nil
}

// Maximum goal verdicts fetched when reconstructing goal-loop state across resumed runs.
const verdictsRead = 1000

// carried returns the goal turn count and finalization state accumulated across prior interrupted runs in the resumed session.
func (a *attempt) carried(prior board.Run) (int, bool) {
	runs, err := a.store.Runs(a.quiet, a.task.ID)
	at := slices.IndexFunc(runs, func(run board.Run) bool { return run.ID == prior.ID })
	if err != nil || at < 0 {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("Failed to read task runs while restoring goal turn count")
		return prior.Turns, false
	}
	turns, chain := 0, map[int64]bool{}
	for i := at; i >= 0; i-- {
		chain[runs[i].ID] = true
		turns += runs[i].Turns
		if runs[i].Resumes == 0 || i == 0 || runs[i-1].Outcome != board.OutcomeInterrupted {
			break
		}
	}
	verdicts, _, err := a.store.Events(a.quiet, board.EventQuery{Task: a.task.ID, Kinds: []string{board.EventGoal}, Limit: verdictsRead})
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("Failed to read goal verdicts while restoring goal loop")
		return turns, false
	}
	finalized := false
	for _, verdict := range verdicts {
		finalized = finalized || chain[verdict.Run] && verdict.Payload["verdict"] == verdictDone
	}
	return turns, finalized
}

// vanished reports whether the assignee profile or active session no longer exists.
func (a *attempt) vanished() bool {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	return !a.dispatcher.config.Exists(a.task.Assignee) || session != "" && !a.kept(session)
}

// heard reports whether a comment is non-empty external input (not written by the active worker run or the dispatcher).
func (a *attempt) heard(comment board.Comment) bool {
	return comment.Run == 0 && comment.Author != dispatcher && strings.TrimSpace(comment.Body) != ""
}

// kept reports whether the session still exists in the assignee profile's session store.
func (a *attempt) kept(session string) bool {
	store, err := a.dispatcher.host.Store(a.config)
	if err != nil {
		return false
	}
	found, err := store.Get(a.quiet, session)
	return err == nil && found.GetProfile() == a.task.Assignee
}

// Image collection limits for the initial turn.
const (
	maxPictures = 4
	maxPicture  = 5 << 20
	pictureWait = 30 * time.Second
)

// pictures collects up to four unique images for a fresh session from task attachments, local paths, and URLs, honoring profile guards.
func (a *attempt) pictures() ([]*sessionsv1.Media, []string) {
	var out []*sessionsv1.Media
	var named []string
	taken := map[string]bool{}
	// Add valid image bytes and their reference line once per source.
	keep := func(source, line string, data []byte) error {
		media, err := picture(data)
		if err != nil {
			return err
		}
		taken[source] = true
		out = append(out, media)
		named = append(named, line)
		return nil
	}
	// Load a local image file if it is regular, within size limits, and not yet included.
	file := func(path string) {
		if len(out) == maxPictures || taken[path] {
			return
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxPicture {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) > maxPicture {
			return
		}
		if err := keep(path, "[Image attached at: "+path+"]", data); err != nil {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Str("path", path).Err(err).
				Msg("Skipped invalid task image for worker")
		}
	}
	attachments, err := a.store.Attachments(a.quiet, a.task.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("Failed to read task attachments for initial turn")
	}
	// Sniff image attachments by content rather than trusting stored MIME metadata.
	for _, attachment := range attachments {
		if kind, _, err := mime.ParseMediaType(attachment.Type); err == nil && strings.HasPrefix(kind, "image/") {
			file(filepath.Clean(attachment.Path))
		}
	}
	for _, path := range fsx.Mentioned(a.task.Body, images.Endings...) {
		if len(out) == maxPictures {
			return out, named
		}
		if refusal := a.dispatcher.host.Unreadable(a.config, path); refusal != "" {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Str("path", path).Str("refusal", refusal).
				Msg("Skipped task image blocked by profile file guards")
			continue
		}
		file(path)
	}
	for _, address := range images.URLs(a.task.Body) {
		if len(out) == maxPictures {
			break
		}
		data, err := a.fetched(address)
		if err == nil {
			err = keep(address, "[Image attached: "+address+"]", data)
		}
		if err != nil {
			// Log only the host because the full URL may contain credentials.
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Str("host", hostOf(address)).Err(err).
				Msg("Failed to fetch task image URL for worker")
		}
	}
	return out, named
}

// picture sniffs image bytes and converts non-universal formats (excluding SVG) to PNG.
func picture(data []byte) (*sessionsv1.Media, error) {
	kind := images.Sniff(data)
	switch {
	case kind == "":
		return nil, errors.New("bytes are not an image")
	case kind == "image/svg+xml":
		return nil, errors.New("SVG images cannot be sent to models")
	case slices.Contains(images.Universal, kind):
		return &sessionsv1.Media{MimeType: kind, Data: data}, nil
	}
	converted, err := images.PNG(data, kind)
	if err != nil {
		return nil, fmt.Errorf("failed to convert %s image to PNG: %w", kind, err)
	}
	return &sessionsv1.Media{MimeType: "image/png", Data: converted}, nil
}

// fetched downloads up to maxPicture bytes from an image URL within pictureWait, enforcing secret, blocklist, and SSRF checks.
func (a *attempt) fetched(address string) ([]byte, error) {
	if web.CarriesSecret(a.config, address) {
		return nil, errors.New("URL appears to contain a secret")
	}
	if block := web.Blocked(a.config, address); block != nil {
		return nil, errors.New(block.Message)
	}
	if !web.SafeURL(a.config, address) {
		return nil, errors.New(web.BlockedPrivate)
	}
	ctx, cancel := context.WithTimeout(a.ctx, pictureWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, unaddressed(err)
	}
	request.Header.Set("Accept", "image/*")
	client := web.Client(a.config, 0, true)
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return nil, unaddressed(err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, fmt.Errorf("server returned HTTP %s", cmp.Or(response.Status, strconv.Itoa(response.StatusCode)))
	}
	if response.ContentLength > maxPicture {
		return nil, fmt.Errorf("image exceeds %d MiB limit", maxPicture>>20)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxPicture+1))
	if err != nil {
		return nil, unaddressed(err)
	}
	if len(data) > maxPicture {
		return nil, fmt.Errorf("image exceeds %d MiB limit", maxPicture>>20)
	}
	return data, nil
}

// unaddressed strips the request URL from a url.Error so secrets in query strings or paths are not leaked.
func unaddressed(err error) error {
	if failed, ok := errors.AsType[*url.Error](err); ok {
		return failed.Err
	}
	return err
}

// hostOf returns the URL host, or an empty string if parsing fails.
func hostOf(address string) string {
	if parsed, err := url.Parse(address); err == nil {
		return parsed.Host
	}
	return ""
}

// halted returns the pending stop ending if this attempt was stopped or icebath is shutting down.
func (a *attempt) halted() (board.Ending, bool) {
	a.mu.Lock()
	chosen := a.chosen
	a.mu.Unlock()
	switch {
	case chosen != nil:
		return *chosen, true
	case a.ctx.Err() != nil:
		return board.Ending{Outcome: board.OutcomeInterrupted, Error: shutdownWords}, true
	}
	return board.Ending{}, false
}

// limit returns the remaining runtime budget for the next turn, or false if the task's MaxRuntime has elapsed.
func (a *attempt) limit() (time.Duration, bool) {
	if a.task.MaxRuntime <= 0 {
		return 0, true
	}
	left := a.task.MaxRuntime - time.Since(a.run.Started)
	return left, left > 0
}

// timedOut builds the timeout ending for a run that exceeded MaxRuntime.
func (a *attempt) timedOut() board.Ending {
	elapsed, limit := int64(time.Since(a.run.Started)/time.Second), int64(a.task.MaxRuntime/time.Second)
	return board.Ending{Outcome: board.OutcomeTimedOut, Error: timedOutWords(elapsed, limit), Counts: true,
		Detail: map[string]any{"elapsed_seconds": elapsed, "limit_seconds": limit}}
}

// Timing and buffer constants for monitoring a running turn.
const (
	stepBuffer   = 256
	lookEvery    = 5 * time.Second
	steerEvery   = 6 * time.Second
	handoffGrace = 2 * time.Minute
	staleGap     = time.Hour
)

// senderRefused aborts a worker turn when the task's chat sender no longer has access in their originating chat.
type senderRefused struct{ why string }

func (e *senderRefused) Error() string { return e.why }

// turn dispatches one worker turn through the runner host and waits for it to finish.
func (a *attempt) turn(next message, limit time.Duration) (*runner.Run, error) {
	host := a.dispatcher.host
	text := a.told(next.text)
	// Attributes the turn to the task's current chat sender, which edits or comments may have updated since claiming.
	now := a.current()
	by := now.By
	// Requeues the task if the chat sender lost access in their originating chat.
	if why := a.dispatcher.refused(a.quiet, now); why != "" {
		a.log("The worker was not sent its next message. " + why)
		return nil, &senderRefused{why: why}
	}
	a.mu.Lock()
	session := a.session
	a.questions = nil
	a.by = by
	a.mu.Unlock()
	a.log("Sent to worker: " + cmp.Or(next.display, strs.Line(text)))
	steps := make(chan runner.Step, stepBuffer)
	ended := make(chan struct{})
	request := runner.Request{Profile: a.task.Assignee, Source: board.Source, Origin: a.origin, Title: a.task.Title, Session: session,
		Directory: a.task.Workspace.Path, Text: text, Display: next.display, Media: next.media, Author: by, Asked: now.Session,
		Model: a.task.Model, Provider: a.task.Provider, Effort: a.task.Effort, Skills: a.skills, Settings: a.settings(now), Scope: a.scope,
		Unattended: true, Finite: true, Hidden: true, Limit: limit, Idle: workerIdle, Watch: a.watch(steps),
		// Identify each worker turn as a kanban execution scoped to the task's board.
		Worker: string(workers.KindKanban), Principal: authority.PrincipalKanban.With(a.slug)}
	ran, err := host.Dispatch(a.quiet, request, func(*runner.Run) { close(ended) })
	if err != nil {
		return nil, err
	}
	written := make(chan struct{})
	go a.record(ran, steps, written)
	// Cancel now if stop was requested before Dispatch returned a run.
	a.mu.Lock()
	stopped, why := a.chosen != nil, a.why
	a.mu.Unlock()
	if stopped {
		host.CancelOf(a.task.Assignee, board.Source, a.origin, why)
	}
	a.follow(ran, ended)
	// No more steps arrive after the run finishes.
	close(steps)
	<-written
	a.bind(cmp.Or(ran.Reply.Session, ran.Current()))
	return ran, nil
}

// current reloads the task from the board to get the latest author and guard, falling back to the claimed snapshot on error.
func (a *attempt) current() board.Task {
	task, err := a.store.Task(a.quiet, a.task.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).Msg("Failed to reread task sender before a worker turn")
		return a.task
	}
	return task
}

// Disable runner idle timeouts for board workers. Board heartbeats track progress, so quiet long commands are not mistaken for hangs.
const workerIdle = -1

// settings returns per-attempt config overrides for required board tools, writable folders, and raised command timeouts.
// Guarded chat tasks (now.Guard) do not receive extra writable folders because those skip approval for local work.
func (a *attempt) settings(now board.Task) map[string]any {
	values := map[string]any{}
	disabled := a.config.GetStringSlice(toolsconfig.Disabled)
	kept := slices.DeleteFunc(slices.Clone(disabled), func(name string) bool { return slices.Contains(workerTools, name) })
	if len(kept) != len(disabled) {
		values[toolsconfig.Disabled] = strs.List(kept)
	}
	// Prefer task-level writable folders over board-level defaults.
	folders := a.task.Writable
	if len(folders) == 0 {
		if owner, err := a.dispatcher.boards.Board(a.slug); err == nil {
			folders = owner.Writable
		}
	}
	if len(folders) > 0 && now.Guard != "" {
		a.log("Writable folders " + strings.Join(folders, ", ") + " were not given to this worker. " + now.Guard)
		// An earlier turn may have stored the folders on the worker session, so this turn sets the profile's own value back.
		values[toolsconfig.WriteSafeRoot] = a.config.GetString(toolsconfig.WriteSafeRoot)
		folders = nil
	}
	maps.Copy(values, toolsconfig.JobSettings(folders))
	if a.task.MaxRuntime > 0 {
		raised := max(a.task.MaxRuntime-board.TerminalGrace, time.Second)
		for _, key := range []string{terminalconfig.Timeout, toolsconfig.MaxForeground} {
			if _, setting, known := a.config.Setting(key); known && raised > a.config.GetDuration(key) {
				values[key] = setting.Kept(raised)
			}
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// scope attaches the attempt, task hook context, and provider cache affinity to a turn context.
func (a *attempt) scope(ctx context.Context) context.Context {
	return provider.WithAffinity(hooks.WithBoardTask(board.Within(ctx, a.within), a.task.ID), board.Affinity(a.task.ID))
}

// follow polls board run state and steers the running reply with new task comments until the turn finishes.
func (a *attempt) follow(ran *runner.Run, ended <-chan struct{}) {
	look := time.NewTicker(lookEvery)
	defer look.Stop()
	steer := time.NewTicker(steerEvery)
	defer steer.Stop()
	var handed time.Time
	stopped := false
	for {
		select {
		case <-ended:
			return
		case <-look.C:
			a.bind(ran.Current())
			a.look(&handed, &stopped)
		case <-steer.C:
			a.steer()
		}
	}
}

// look checks the board run state during an active turn and cancels the turn on external close, handoff timeout, runtime limit, or staleness.
func (a *attempt) look(handed *time.Time, stopped *bool) {
	if *stopped {
		return
	}
	host := a.dispatcher.host
	run, open, err := a.store.Current(a.quiet, a.task.ID, a.run.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("Failed to read attempt run during turn")
		return
	}
	if !open || run.Outcome != "" {
		switch {
		case !slices.Contains(board.Handed, run.Outcome):
			*stopped = true
			host.CancelOf(a.task.Assignee, board.Source, a.origin, changedWhy)
		case handed.IsZero():
			*handed = time.Now()
		case time.Since(*handed) >= handoffGrace:
			*stopped = true
			host.CancelOf(a.task.Assignee, board.Source, a.origin, handedWhy)
		}
		return
	}
	if _, left := a.limit(); !left {
		*stopped = true
		a.stop(a.timedOut(), limitWhy)
		return
	}
	timeout := a.dispatcher.config.GetDuration(kanbanconfig.StaleTimeout)
	elapsed := time.Since(run.Started)
	beat := !run.Heartbeat.IsZero()
	if timeout <= 0 || elapsed <= timeout || beat && time.Since(run.Heartbeat) <= staleGap {
		return
	}
	seconds, age := int64(elapsed/time.Second), int64(0)
	detail := map[string]any{"elapsed_seconds": seconds, "timeout_seconds": int64(timeout / time.Second), "last_heartbeat_at": nil,
		"heartbeat_age_seconds": nil}
	if beat {
		age = int64(time.Since(run.Heartbeat) / time.Second)
		detail["last_heartbeat_at"], detail["heartbeat_age_seconds"] = run.Heartbeat.Unix(), age
	}
	*stopped = true
	a.stop(board.Ending{Outcome: board.OutcomeStale, Error: staleWords(seconds, age, beat), Detail: detail}, staleWhy)
}

// stop cancels the active turn and records the first stop reason and ending for settlement.
func (a *attempt) stop(ending board.Ending, why string) {
	a.mu.Lock()
	if a.chosen == nil {
		a.chosen, a.why = &ending, why
	}
	why = a.why
	a.mu.Unlock()
	a.cancel()
	a.dispatcher.host.CancelOf(a.task.Assignee, board.Source, a.origin, why)
}

// settle records the attempt outcome on the board, tripping systemic crashes and firing stale hooks.
func (a *attempt) settle(ending board.Ending) {
	if ending.Outcome == board.OutcomeCrashed && ending.Counts && !ending.Trip && a.dispatcher.systemic(a.slug, ending.Error)[0] {
		ending.Limit, ending.Trip = 1, true
	}
	a.mu.Lock()
	output, session := a.output, a.session
	a.mu.Unlock()
	settled, ok := a.dispatcher.settle(a.quiet, a.store, a.task, a.run, spoken(ending, output))
	if ok && ending.Outcome == board.OutcomeStale {
		a.dispatcher.staled(a.quiet, a.store, a.task, a.run, session, true, settled)
	}
}

// bind records the worker's session ID on the board run whenever it changes.
func (a *attempt) bind(session string) {
	if session == "" {
		return
	}
	a.mu.Lock()
	a.session = session
	same, resumes := session == a.bound, a.resumes
	a.mu.Unlock()
	if same {
		return
	}
	if err := a.store.Bind(a.quiet, a.task.ID, a.run.ID, session, resumes); err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Str("session", session).Err(err).
			Msg("Failed to bind session to attempt run")
		return
	}
	a.mu.Lock()
	a.bound = session
	a.mu.Unlock()
}

// sleep waits for the specified duration, returning false if the attempt context is canceled first.
func (a *attempt) sleep(wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-a.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
