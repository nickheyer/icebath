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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/images"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One attempt this icebath runs at a task: its board, the run it holds, the session its turns go on in, and what stops it
type attempt struct {
	dispatcher *Dispatcher
	store      *board.Store
	// Slug of the board, and the attempt's key among those this icebath runs
	slug, key string
	// The task as it was claimed, its workspace readied, and the run the claim opened
	task board.Task
	run  board.Run
	// Skills its turns load, and the settings of the profile the worker runs as
	skills []string
	config *config.Config
	// Origin of its turns, and the attempt their contexts carry
	origin string
	within board.Attempt
	// Ends when the attempt is stopped here or icebath stops. What the attempt writes to the board goes on with quiet
	ctx    context.Context
	cancel context.CancelFunc
	quiet  context.Context
	// Closed once the attempt let go of its lock and left the dispatcher
	done chan struct{}
	// What its first turn sent, the retries in place it took, the goal turns judged, and whether a goal-mode worker was asked to finish
	first     message
	retries   int
	turns     int
	finalized bool

	mu sync.Mutex
	// Session its turns go on in, empty before one is made, and the one its run was last bound to
	session, bound string
	// Times its session went on from one an earlier attempt left
	resumes int
	// How it settles once the turn it stopped ended, nil while it stopped none, and why it stopped it
	chosen *board.Ending
	why    string
	// Questions the worker asked in the turn going on, and the text of its last reply
	questions []string
	output    string
	// Last comment of the task read, and those that wait to be told to the worker
	seen    int64
	waiting []board.Comment
	// Steps the log missed as they came faster than it was written, and when the run last beat
	dropped int
	beaten  time.Time
}

// What a turn sends: the text the agent is sent, what the transcript shows in its place when not empty, and the pictures it hands the
// model
type message struct {
	text, display string
	media         []*sessionsv1.Media
}

// Turns a goal-mode task takes at most when it names none
const goalTurns = 20

// The attempt at the task the claim opened, its context ending as icebath stops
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

// Runs the attempt to its end: its first turn, then one more for as long as how the turn before ended asks for one, then its settle,
// unless the worker or someone else closed its run first. A failure of the dispatcher itself stops the turn going on and settles the
// attempt rather than ending icebath
func (a *attempt) work() {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("board", a.slug).Str("task", a.task.ID).Str("error", fmt.Sprint(p)).
				Msg("The dispatcher failed while it ran an attempt at a task")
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

// What the first turn sends: in the session an interrupted attempt of the task left, while that session is still there and of the
// profile, the resume prompt with the comments written since, the goal loop going on from where the session left it. Otherwise the worker
// context in a fresh session, with the pictures attached to the task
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
				a.log(fmt.Sprintf("Goes on from goal turn %d/%d of the session", a.turns, a.within.Turns))
			}
		}
		if err := a.store.Note(a.quiet, a.task.ID, a.run.ID, board.EventResumed, map[string]any{"session": prior.Session,
			"resumes": prior.Resumes + 1}, false); err != nil {
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
				Msg("An attempt reused an earlier session, and that was not recorded")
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

// Most goal verdicts of a task read to carry its goal loop on in the session an interrupted attempt left
const verdictsRead = 1000

// Goal turns the attempts that went on in the session took before this one, and whether one of them asked the worker to finish, which an
// attempt going on in that session carries on with as one worker would: the interrupted run it goes on from, and back from that each run
// that went on from the one before it
func (a *attempt) carried(prior board.Run) (int, bool) {
	runs, err := a.store.Runs(a.quiet, a.task.ID)
	at := slices.IndexFunc(runs, func(run board.Run) bool { return run.ID == prior.ID })
	if err != nil || at < 0 {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("A task's runs could not be read to continue its goal turns")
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
			Msg("A task's goal verdicts could not be read to continue its goal loop")
		return turns, false
	}
	finalized := false
	for _, verdict := range verdicts {
		finalized = finalized || chain[verdict.Run] && verdict.Payload["verdict"] == verdictDone
	}
	return turns, finalized
}

// Whether the worker's profile, or the session its turns go on in, is no longer there to send a turn to: a change a person made, as the
// runner host tells of one made while a turn runs
func (a *attempt) vanished() bool {
	a.mu.Lock()
	session := a.session
	a.mu.Unlock()
	return !a.dispatcher.config.Exists(a.task.Assignee) || session != "" && !a.kept(session)
}

// Whether the comment is one the worker is told: written by a person, a planner or a worker of another task rather than by a worker of
// this task in a turn of its own or by the dispatcher, with words in it. A person whose profile is the task's own is heard as well
func (a *attempt) heard(comment board.Comment) bool {
	return comment.Run == 0 && comment.Author != dispatcher && strings.TrimSpace(comment.Body) != ""
}

// Whether the session is still in the store of the worker's profile, and is of that profile
func (a *attempt) kept(session string) bool {
	store, err := a.dispatcher.host.Store(a.config)
	if err != nil {
		return false
	}
	found, err := store.Get(a.quiet, session)
	return err == nil && found.GetProfile() == a.task.Assignee
}

// Most pictures the first turn hands the model, most bytes of one, and longest an address may take to serve one
const (
	maxPictures = 4
	maxPicture  = 5 << 20
	pictureWait = 30 * time.Second
)

// The pictures the first turn of a fresh session hands the model, each once and at most four, and a line for each naming the file or the
// address it came from, which the worker's tools take: the images attached to the task, oldest first, then the image files of this
// computer the task's body names outside its code, then the image addresses it names there, in the order named. Files the guards of the
// worker's profile keep from being read and addresses its web settings refuse are left out
func (a *attempt) pictures() ([]*sessionsv1.Media, []string) {
	var out []*sessionsv1.Media
	var named []string
	taken := map[string]bool{}
	// The bytes as a picture named by the line, an error when they are none a model can be handed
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
	// The file as a picture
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
				Msg("An image of a task could not be handed to its worker")
		}
	}
	attachments, err := a.store.Attachments(a.quiet, a.task.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("A task's attachments could not be read for its first turn")
	}
	// An attachment the board holds as an image goes as the type its bytes are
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
				Msg("An image in a task's body is blocked for its worker by its profile's guards")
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
			// The host alone is logged, as the rest of an address may carry a key
			log.Debug().Str("board", a.slug).Str("task", a.task.ID).Str("host", hostOf(address)).Err(err).
				Msg("An image address in a task's body could not be handed to its worker")
		}
	}
	return out, named
}

// The bytes as a picture of the type they are, converted to PNG when a model would not read that type as it is. An error for bytes that
// are no image, for an SVG, and for an image that can't be converted
func picture(data []byte) (*sessionsv1.Media, error) {
	kind := images.Sniff(data)
	switch {
	case kind == "":
		return nil, errors.New("the bytes are not an image")
	case kind == "image/svg+xml":
		return nil, errors.New("the image is an SVG, which a model is not handed")
	case slices.Contains(images.Universal, kind):
		return &sessionsv1.Media{MimeType: kind, Data: data}, nil
	}
	converted, err := images.PNG(data, kind)
	if err != nil {
		return nil, fmt.Errorf("the %s image could not be converted to PNG: %w", kind, err)
	}
	return &sessionsv1.Media{MimeType: "image/png", Data: converted}, nil
}

// The bytes an image address serves, at most maxPicture of them within pictureWait, redirects followed and every connection checked as it
// is made. An address that carries what looks like a key, that the website blocklist of the worker's profile refuses, or that leads to a
// private network is not asked
func (a *attempt) fetched(address string) ([]byte, error) {
	if web.CarriesSecret(a.config, address) {
		return nil, errors.New("the address carries what looks like a key")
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
		return nil, fmt.Errorf("the server answered %s", cmp.Or(response.Status, strconv.Itoa(response.StatusCode)))
	}
	if response.ContentLength > maxPicture {
		return nil, fmt.Errorf("the image is larger than %d MiB", maxPicture>>20)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxPicture+1))
	if err != nil {
		return nil, unaddressed(err)
	}
	if len(data) > maxPicture {
		return nil, fmt.Errorf("the image is larger than %d MiB", maxPicture>>20)
	}
	return data, nil
}

// The error without the address it names, which may carry a key
func unaddressed(err error) error {
	if failed, ok := errors.AsType[*url.Error](err); ok {
		return failed.Err
	}
	return err
}

// Host of an address, empty for one that can't be read
func hostOf(address string) string {
	if parsed, err := url.Parse(address); err == nil {
		return parsed.Host
	}
	return ""
}

// How the attempt settles before its next turn once it was stopped here or icebath stops. false while it goes on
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

// Longest the next turn may take, none when the task names no limit. false once its run took all of it
func (a *attempt) limit() (time.Duration, bool) {
	if a.task.MaxRuntime <= 0 {
		return 0, true
	}
	left := a.task.MaxRuntime - time.Since(a.run.Started)
	return left, left > 0
}

// Ending of a run that went past the most its task may take
func (a *attempt) timedOut() board.Ending {
	elapsed, limit := int64(time.Since(a.run.Started)/time.Second), int64(a.task.MaxRuntime/time.Second)
	return board.Ending{Outcome: board.OutcomeTimedOut, Error: timedOutWords(elapsed, limit), Counts: true,
		Detail: map[string]any{"elapsed_seconds": elapsed, "limit_seconds": limit}}
}

// Steps of a turn that wait for the log before more are counted as missed, how often the board is read and the comments are looked at
// while a turn goes on, how long a turn may run on after its worker handed the task back, and how long without a heartbeat makes a run
// that went past the stale limit stale
const (
	stepBuffer   = 256
	lookEvery    = 5 * time.Second
	steerEvery   = 6 * time.Second
	handoffGrace = 2 * time.Minute
	staleGap     = time.Hour
)

// Sends the message into the attempt's session, one made for it when it has none yet, through the runner host, and follows the turn to its
// end: the run, or why it did not start
func (a *attempt) turn(next message, limit time.Duration) (*runner.Run, error) {
	host := a.dispatcher.host
	text := a.told(next.text)
	a.mu.Lock()
	session := a.session
	a.questions = nil
	a.mu.Unlock()
	a.log("Sent the worker: " + cmp.Or(next.display, strs.Line(text)))
	steps := make(chan runner.Step, stepBuffer)
	ended := make(chan struct{})
	request := runner.Request{Profile: a.task.Assignee, Source: board.Source, Origin: a.origin, Title: a.task.Title, Session: session,
		Directory: a.task.Workspace.Path, Text: text, Display: next.display, Media: next.media, Model: a.task.Model,
		Provider: a.task.Provider, Effort: a.task.Effort, Skills: a.skills, Settings: a.settings(), Scope: a.scope, Unattended: true,
		Finite: true, Hidden: true, Limit: limit, Idle: workerIdle, Watch: a.watch(steps),
		// Each turn of the worker is a kanban execution, and its message is admitted for the task's board. Every turn is an input of its
		// own, so the agent makes a request id for each
		Worker: string(workers.KindKanban), Principal: authority.PrincipalKanban.With(a.slug)}
	ran, err := host.Dispatch(a.quiet, request, func(*runner.Run) { close(ended) })
	if err != nil {
		return nil, err
	}
	written := make(chan struct{})
	go a.record(ran, steps, written)
	// A stop asked just as the turn began found no run of it to stop yet
	a.mu.Lock()
	stopped, why := a.chosen != nil, a.why
	a.mu.Unlock()
	if stopped {
		host.CancelOf(a.task.Assignee, board.Source, a.origin, why)
	}
	a.follow(ran, ended)
	// What drives the run tells it no step once the run ended
	close(steps)
	<-written
	a.bind(cmp.Or(ran.Reply.Session, ran.Current()))
	return ran, nil
}

// Idle limit of a worker's turns in the runner host: none, as the board tells a worker that makes no progress by its heartbeats, so a
// long command that says nothing is not taken for a worker that hangs
const workerIdle = -1

// What the worker's turns take over the settings of its profile: the tools of the board it never goes without, and the limit of its
// commands and the longest a command it waits for may take, each raised to the task's own, less a grace, where that is longer. nil when
// they take nothing
func (a *attempt) settings() map[string]any {
	values := map[string]any{}
	disabled := a.config.GetStringSlice(toolsconfig.Disabled)
	kept := slices.DeleteFunc(slices.Clone(disabled), func(name string) bool { return slices.Contains(workerTools, name) })
	if len(kept) != len(disabled) {
		values[toolsconfig.Disabled] = strs.List(kept)
	}
	// The task's own Writable folders, otherwise the board's
	folders := a.task.Writable
	if len(folders) == 0 {
		if owner, err := a.dispatcher.boards.Board(a.slug); err == nil {
			folders = owner.Writable
		}
	}
	maps.Copy(values, filesconfig.JobSettings(folders))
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

// Context a turn of the worker runs in: the attempt on it, which its tools, its prompt and its stop read, the task its hooks fire for, and
// the key every request made for the task sticks by
func (a *attempt) scope(ctx context.Context) context.Context {
	return provider.WithAffinity(hooks.WithBoardTask(board.Within(ctx, a.within), a.task.ID), board.Affinity(a.task.ID))
}

// Follows the turn until it ended: every few seconds the session it is in and what the board says of its run, and the comments people
// wrote on the task, which the running reply is steered with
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

// What the board says of the run while its turn goes on: a run someone else closed stops the turn, one the worker handed back stops it
// once it ran on for a while after, one older than the most its task may run is stopped as timed out, whether its turn runs or waits for
// a place, and one that went past the stale limit with no heartbeat for an hour is stopped as stale. A turn asked to stop once is not
// asked again
func (a *attempt) look(handed *time.Time, stopped *bool) {
	if *stopped {
		return
	}
	host := a.dispatcher.host
	run, open, err := a.store.Current(a.quiet, a.task.ID, a.run.ID)
	if err != nil {
		log.Debug().Str("board", a.slug).Str("task", a.task.ID).Err(err).
			Msg("An attempt's run could not be read during its turn")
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

// Stops the attempt here: the turn going on is stopped and no turn follows, the attempt settling as the ending says unless the turn ended
// otherwise first. The first stop's ending and words are kept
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

// Settles the attempt as the ending says, a crash with the worker's last words after its own. A counted crash whose cause as many attempts
// of the board shared within an interval as make a failure of them all trips its task for good. The hooks are told of a worker that went
// stale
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

// Notes the session the worker's turns go on in on its run, the first time recording that the worker started. A session it was bound to
// already is left as it is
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
			Msg("An attempt's session was not recorded on its run")
		return
	}
	a.mu.Lock()
	a.bound = session
	a.mu.Unlock()
}

// Waits the length, false when the attempt was stopped first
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
