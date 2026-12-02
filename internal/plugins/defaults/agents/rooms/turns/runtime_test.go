package turns

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// How fast the runtimes of the test go where the real ones wait long: between two looks at rooms with nothing going on, for a record of
// the run of a lost reply, and before a reply of a profile whose folder moved is started again
const (
	lookEvery = 20 * time.Millisecond
	lostFor   = 150 * time.Millisecond
	heldFor   = 300 * time.Millisecond
)

// How long the test waits for the rooms to come to what it expects, and how often it looks meanwhile
const (
	patience = 30 * time.Second
	glance   = 5 * time.Millisecond
)

// What a member asks the person about the command it wants approved
const wipes = "It removes the notes of the room."

// Who sends the messages of the test
var person = room.Actor{Kind: room.ActorUser, ID: "local", Name: "Nick", Profile: "default"}

// A place a run waits at until the test lets it go or the run is stopped
type parked struct {
	// Closed once the run got there, and closed by the test to let it go on
	reached, release chan struct{}
}

func park() *parked {
	return &parked{reached: make(chan struct{}), release: make(chan struct{})}
}

// What the test has a member do with one run of its profile
type act struct {
	// What it answers, and the words and the kind it fails with instead when it fails
	text, failure, cause string
	// Where it waits before it answers, nil for a member that does not wait
	hold *parked
	// Command it asks the person to approve before it answers, and what it answers when the person does; its text when not
	confirm, approved string
	// Name of the file it was handed that it ends its answer with what it holds of, empty for a member that reads none
	reads string
}

// An agent of the test's own in place of the real one: it makes the session of a run that names none, as the agent does, and has each
// member do what the test set for it
type scripted struct {
	host *runner.Runner
	gate *approvals.Approvals
	// Member each profile is seated as in the rooms of the test
	seats map[string]string

	mu sync.Mutex
	// What the members do with their next runs, by room and member, the first set first, and what one does whenever nothing else is
	// set for it; a member nothing is set for passes
	next   map[string][]act
	always map[string]act
	// The runs driven, in the order they began; and by the origin of each try how often it was driven, when it began and the session
	// it ran in
	drove []runner.Request
	calls map[string]int
	began map[string]time.Time
	ran   map[string]string
}

func (s *scripted) Sources() []runner.Source { return nil }

func (s *scripted) Note(context.Context, string, string) error { return nil }

func (s *scripted) Idle(string) bool { return true }

func (s *scripted) Drive(ctx context.Context, run *runner.Run) (runner.Reply, error) {
	id, _, _ := strings.Cut(run.Origin, "/")
	key := id + "/" + s.seats[run.Profile]
	s.mu.Lock()
	s.drove = append(s.drove, run.Request)
	s.calls[run.Origin]++
	s.began[run.Origin] = time.Now()
	does, set := s.always[key]
	if queue := s.next[key]; len(queue) > 0 {
		does, set = queue[0], true
		s.next[key] = queue[1:]
	}
	s.mu.Unlock()
	if !set {
		does = act{text: "(pass)"}
	}
	settings := s.host.Settings(run.Profile)
	store, err := s.host.Store(settings)
	if err != nil {
		return runner.Reply{}, err
	}
	session := run.Session
	if session == "" {
		title, err := store.NextTitle(ctx, run.Profile, run.Title)
		if err != nil {
			return runner.Reply{}, err
		}
		made, err := store.Create(ctx, &sessionsv1.Session{Profile: run.Profile, Source: run.Source, Title: title, Hidden: run.Hidden})
		if err != nil {
			return runner.Reply{}, err
		}
		session = made.GetId()
	}
	run.In(session)
	s.mu.Lock()
	s.ran[run.Origin] = session
	s.mu.Unlock()
	reply := runner.Reply{Session: session, Text: does.text, Failure: does.failure, Cause: does.cause}
	stopped := runner.Reply{Session: session, Stopped: true}
	if does.hold != nil {
		close(does.hold.reached)
		select {
		case <-does.hold.release:
		case <-ctx.Done():
			return stopped, nil
		}
	}
	if does.confirm != "" {
		// The prompts of the session are told to what follows the run as they change, as the agent tells them
		s.gate.Watch(session, func() {
			if run.Watch == nil {
				return
			}
			step := runner.Step{Prompted: true}
			for _, prompt := range s.gate.Pending(session) {
				waits := runner.Approval{ID: prompt.ID, Command: prompt.Command, Reason: prompt.Description, Title: prompt.Title,
					Deadline: prompt.Deadline}
				for _, choice := range prompt.Choices {
					waits.Choices = append(waits.Choices, runner.Choice{Value: choice.Value, Label: choice.Label})
				}
				step.Approvals = append(step.Approvals, waits)
			}
			run.Watch(step)
		})
		yes, _ := s.gate.Confirm(ctx, approvals.Context{Session: session, Config: settings, Source: run.Source}, does.confirm, wipes)
		s.gate.Unwatch(session, "the reply ended")
		if ctx.Err() != nil {
			return stopped, nil
		}
		if yes {
			reply.Text = does.approved
		}
	}
	if does.reads != "" {
		// Each file a member is handed comes as a line of what it is sent, which names where the file was put for it
		var data []byte
		err := fmt.Errorf("it was handed no file named %s", does.reads)
		for _, told := range strings.Split(run.Text, "\n") {
			if path, handed := strings.CutPrefix(told, "[Shared attachment] file: "); handed && filepath.Base(path) == does.reads {
				data, err = os.ReadFile(path)
			}
		}
		if err != nil {
			reply.Failure = fmt.Sprintf("The member could not read the file %s: %v.", does.reads, err)
			return reply, nil
		}
		reply.Text += string(data)
	}
	return reply, nil
}

// Sets what the member of the room does with its next runs, after what was set for it before
func (s *scripted) will(id, member string, acts ...act) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next[id+"/"+member] = append(s.next[id+"/"+member], acts...)
}

// Sets what the member of the room does with every run nothing else is set for
func (s *scripted) keeps(id, member string, does act) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.always[id+"/"+member] = does
}

// The runs of the members of the room, in the order they began
func (s *scripted) runs(id string) []runner.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []runner.Request
	for _, run := range s.drove {
		if strings.HasPrefix(run.Origin, id+"/") {
			out = append(out, run)
		}
	}
	return out
}

// How often each try of the replies of the room was driven, by the origin of its run
func (s *scripted) origins(id string) map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for origin, count := range s.calls {
		if strings.HasPrefix(origin, id+"/") {
			out[origin] = count
		}
	}
	return out
}

// How often the try of the origin was driven, when it last began, and the session it ran in
func (s *scripted) try(origin string) (int, time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[origin], s.began[origin], s.ran[origin]
}

// Members that were set something they never came to do, by room and member
func (s *scripted) unsaid() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for key, queue := range s.next {
		if len(queue) > 0 {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// One icebath of the test: its settings in a folder of the test's own with the profiles the members answer as, the hosts a runtime of
// the rooms is made over, the store of the rooms, and the agent of the test in place of the real one
type house struct {
	// The test the house is of, whose end closes what it runs
	top    *testing.T
	config *config.Config
	host   *runner.Runner
	shells *terminal.Terminal
	gate   *approvals.Approvals
	points *hooks.Hooks
	tools  *tools.Registry
	store  *room.Store
	agent  *scripted
	// A folder of the test's own outside the settings, for the files members share
	outside string

	mu sync.Mutex
	// Runtimes that look at the rooms now, the first of them the one the person reaches
	runtimes []*Runtime
}

// A house in a folder of the test's own, set up the way icebath sets itself up, with the profiles default, work and home
func build(t *testing.T) *house {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	points := hooks.New(cfg)
	shells := terminal.New(cfg, points)
	toolset := tools.New(cfg, points)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, shells)
	gate := approvals.New(cfg, &auxiliary.Auxiliary{}, points)
	roomsconfig.Register(cfg)
	fine(t, "loading the settings of the test", cfg.Load())
	for _, name := range []string{"default", "work", "home"} {
		fine(t, "making the profile "+name, os.MkdirAll(cfg.ProfileDir(name), 0o700))
	}
	fine(t, "using the profile default", cfg.Use("default"))
	store := room.New(cfg, host)
	agent := &scripted{host: host, gate: gate, seats: map[string]string{"default": "ann", "work": "bob", "home": "cy", "late": "dee",
		"gone": "gus"}, next: map[string][]act{}, always: map[string]act{}, calls: map[string]int{}, began: map[string]time.Time{},
		ran: map[string]string{}}
	host.Register(agent)
	h := &house{top: t, config: cfg, host: host, shells: shells, gate: gate, points: points, tools: &toolset.Registry, store: store,
		agent: agent, outside: t.TempDir()}
	t.Cleanup(func() {
		host.Close()
		store.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	return h
}

// A runtime over the house that goes at the pace of the test
func (h *house) runtime() *Runtime {
	r := New(h.config, h.store, h.host, h.shells, h.gate, h.points, nil)
	r.idle, r.grace, r.holdFor = lookEvery, lostFor, heldFor
	h.mu.Lock()
	h.runtimes = append(h.runtimes, r)
	h.mu.Unlock()
	return r
}

// A runtime started the way icebath starts its own: registered with the runner host, which starts it with everything else that works
// while icebath runs, and closes it as icebath stops
func (h *house) hosted() *Runtime {
	r := h.runtime()
	h.host.Register(r)
	h.host.Start(h.top.Context())
	return r
}

// One more runtime over the same rooms, as another icebath of this computer runs one, looking at the rooms until the test ends
func (h *house) another() *Runtime {
	r := h.runtime()
	go r.Start(h.top.Context(), h.host)
	h.top.Cleanup(func() { r.Close() })
	return r
}

// Closes the runtime as icebath closes it when it stops, so it no longer looks at the rooms
func (h *house) closes(t *testing.T, r *Runtime) {
	t.Helper()
	fine(t, "closing a runtime of the rooms", r.Close())
	h.mu.Lock()
	h.runtimes = slices.DeleteFunc(h.runtimes, func(each *Runtime) bool { return each == r })
	h.mu.Unlock()
}

// The runtime the person reaches: the first that still looks at the rooms
func (h *house) serving() *Runtime {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runtimes[0]
}

// Has every runtime look at the rooms now
func (h *house) wake() {
	h.mu.Lock()
	all := slices.Clone(h.runtimes)
	h.mu.Unlock()
	for _, r := range all {
		r.Wake()
	}
}

// How long a discussion goes before it pauses, as the settings of the house have it
func (h *house) limits() policy.Limits {
	return policy.Limits{Rounds: h.config.GetInt(roomsconfig.MaxRounds), Messages: h.config.GetInt(roomsconfig.MaxMessages)}
}

// Stops the test when something gave an error where none was expected
func fine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: expected no error, got %v", what, err)
	}
}

// Notes a failure unless the error is the refusal expected
func declined(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: expected the refusal %q, got %v", what, want, err)
	}
}

// Notes a failure when two values that should be the same are not
func equal[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// Waits until the look finds what the test expects, and stops the test with what it found last when that does not come in time
func (h *house) wait(t *testing.T, what string, look func() (string, bool)) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for {
		got, found := look()
		if found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: expected it within %s, got %s", what, patience, got)
		}
		time.Sleep(glance)
	}
}

// Waits until a run got to the place it waits at
func (h *house) reaches(t *testing.T, place *parked, what string) {
	t.Helper()
	select {
	case <-place.reached:
	case <-time.After(patience):
		t.Fatalf("%s: expected it within %s, and the run never got there", what, patience)
	}
}

// The three members every room of the test seats unless it names others
func trio() []room.Member {
	return []room.Member{{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"}, {ID: "bob", Profile: "work", Handle: "bob"},
		{ID: "cy", Profile: "home", Handle: "cy"}}
}

// A room of the id made for the test, seating the members given, the three of every room when none is
func (h *house) room(t *testing.T, id string, members ...room.Member) room.Room {
	t.Helper()
	if len(members) == 0 {
		members = trio()
	}
	seated, err := policy.Seat(members, nil)
	fine(t, "seating the members of the room "+id, err)
	made, fresh, err := h.store.Create(t.Context(), room.Spec{ID: id, Name: "Room " + id, Members: seated})
	fine(t, "making the room "+id, err)
	if !fresh {
		t.Fatalf("making the room %s: expected a new room, got one that was there already", id)
	}
	return made
}

// The room as the store has it now
func (h *house) found(t *testing.T, id string) room.Room {
	t.Helper()
	found, err := h.store.Room(t.Context(), id, false)
	fine(t, "reading the room "+id, err)
	return found
}

// What the service does once the person moved a room on: the stall of the room forgotten, the room prepared at once, and the rooms
// looked at. A preparation that found the room busy is left to the look, as the service leaves it
func (h *house) nudge(t *testing.T, binding room.Binding, after string) {
	t.Helper()
	fine(t, "forgetting the stall of the room "+binding.Room+" after "+after, h.store.Unstall(t.Context(), binding.Room))
	if err := h.serving().Prepare(t.Context(), binding, false); err != nil && !passing(err) {
		t.Errorf("preparing the room %s after %s: expected no error, got %v", binding.Room, after, err)
	}
	h.wake()
}

// Sends a message of the person to the room as the service does: its files bound to its event, the event written, and the room moved on
func (h *house) say(t *testing.T, id, client, text string, files ...room.File) room.Event {
	t.Helper()
	ctx := t.Context()
	found := h.found(t, id)
	draft, err := policy.Say(found, client, person, "", text, files)
	fine(t, "wording the message "+client+" of the room "+id, err)
	if len(files) > 0 {
		ids := make([]string, len(files))
		for i, file := range files {
			ids[i] = file.ID
		}
		_, err := h.store.Commit(ctx, room.Commit{Room: id, Event: draft.ID, Files: ids, Shown: true})
		fine(t, "binding the files of the message "+client+" of the room "+id, err)
	}
	said, _, err := h.store.Append(ctx, draft)
	fine(t, "sending the message "+client+" to the room "+id, err)
	h.nudge(t, found.Binding(), "a message")
	return said
}

// Lets the discussion of the room that paused last go on, as the service does: the event fenced on the log as it was read, read again
// when the log moved on first, and the room moved on
func (h *house) carryOn(t *testing.T, id string) (room.Event, error) {
	t.Helper()
	ctx := t.Context()
	found := h.found(t, id)
	for range 3 {
		pause, err := h.store.Pause(ctx, id, "")
		if err != nil {
			return room.Event{}, err
		}
		draft, err := policy.Continue(found, pause)
		if err != nil {
			return room.Event{}, err
		}
		written, _, err := h.store.Append(ctx, draft)
		if errors.Is(err, room.ErrChanged) {
			continue
		}
		if err != nil {
			return room.Event{}, err
		}
		h.nudge(t, found.Binding(), "a discussion was let go on")
		return written, nil
	}
	return room.Event{}, room.ErrChanged
}

// Every event of the log of the room, oldest first
func (h *house) events(t *testing.T, id string) []room.Event {
	t.Helper()
	var out []room.Event
	for after := int64(0); ; {
		page, err := h.store.Events(t.Context(), id, after, room.PageLimit, false)
		fine(t, "reading the log of the room "+id, err)
		out = append(out, page.Events...)
		if !page.More {
			return out
		}
		after = page.Cursor
	}
}

// The names of the files an event lists, as the lines of a log end with them
func listed(files []room.File) string {
	if len(files) == 0 {
		return ""
	}
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = file.Name
	}
	return " [" + strings.Join(names, ", ") + "]"
}

// One event of a log as a person reads it: who did what
func line(event room.Event) string {
	switch said := event.Payload.(type) {
	case room.Creation:
		return "created"
	case room.Message:
		return "user: " + said.Text + listed(said.Files)
	case room.Start:
		return fmt.Sprintf("started %s g%d", said.Member, said.Generation)
	case room.Reply:
		return said.Member + ": " + said.Text + listed(said.Files)
	case room.Settlement:
		if said.Passed {
			return "passed " + said.Member
		}
		return "settled " + said.Member
	case room.Failure:
		return "failed " + said.Member + ": " + said.Reason + ": " + said.Error
	case room.Cancellation:
		return "cancelled " + said.Member + ": " + said.Reason
	case room.Deferral:
		return fmt.Sprintf("deferred %s g%d: %s", said.Member, said.Generation, said.Reason)
	case room.Halt:
		return "stop " + said.Cancel
	case room.Activity:
		return "rest: " + said.Status + " " + said.Reason
	case room.Continuation:
		return fmt.Sprintf("continued %d", said.Grant)
	case room.Outage:
		return "outage: " + said.Reason + ": " + said.Error
	}
	return event.Kind()
}

// The log of the room as a person reads it, a line an event
func (h *house) lines(t *testing.T, id string) []string {
	t.Helper()
	var out []string
	for _, event := range h.events(t, id) {
		out = append(out, line(event))
	}
	return out
}

// Waits until the log of the room reads as the lines expected, and stops the test with what it reads instead as soon as it reads
// otherwise than they begin, which no later event mends, or when it does not get to their end in time
func (h *house) log(t *testing.T, id, when string, want ...string) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for {
		got := h.lines(t, id)
		switch {
		case slices.Equal(got, want):
			return
		case len(got) > len(want) || !slices.Equal(got, want[:len(got)]):
			t.Fatalf("the log of the room %s %s: expected\n  %s\ngot\n  %s", id, when, strings.Join(want, "\n  "), strings.Join(got, "\n  "))
		case time.Now().After(deadline):
			t.Fatalf("the log of the room %s %s: expected within %s\n  %s\ngot no further than\n  %s", id, when, patience,
				strings.Join(want, "\n  "), strings.Join(got, "\n  "))
		}
		time.Sleep(glance)
	}
}

// How the work of the room stands, false for a room with nothing going on
func (h *house) standing(t *testing.T, id string) (room.Standing, bool) {
	t.Helper()
	standings, err := h.store.Standings(t.Context())
	fine(t, "reading how the work of the rooms stands", err)
	standing, there := standings[id]
	return standing, there
}

// Waits until nothing goes on in the room any more: no reply waits, runs or is put off, no approval waits, and no icebath holds it
func (h *house) quiet(t *testing.T, id string) {
	t.Helper()
	h.wait(t, "the room "+id+" to have nothing going on", func() (string, bool) {
		standing, there := h.standing(t, id)
		return fmt.Sprintf("%+v", standing), !there
	})
}

// Takes the lease of the room as another run of icebath does, once whichever run holds it let it go
func (h *house) takes(t *testing.T, binding room.Binding, process string, ttl time.Duration) room.Lease {
	t.Helper()
	var lease room.Lease
	h.wait(t, "the lease of the room "+binding.Room+" to be free for "+process, func() (string, bool) {
		var err error
		lease, err = h.store.Acquire(t.Context(), binding, process, ttl)
		if err != nil && !errors.Is(err, room.ErrLeaseHeld) {
			t.Fatalf("taking the lease of the room %s as %s: expected no error, got %v", binding.Room, process, err)
		}
		return "another run of icebath holding it", err == nil
	})
	return lease
}

// The newest reply the room owes or owed the member
func (h *house) reply(t *testing.T, id, member string) room.Task {
	t.Helper()
	tasks, err := h.store.Tasks(t.Context(), id)
	fine(t, "reading the replies of the room "+id, err)
	for _, task := range slices.Backward(tasks) {
		if task.Work.Member == member {
			return task
		}
	}
	t.Fatalf("the replies of the room %s: expected one of %s, got none among %d", id, member, len(tasks))
	return room.Task{}
}

// Waits until one approval waits in the room, and gives it
func (h *house) asked(t *testing.T, id string) room.Ask {
	t.Helper()
	var ask room.Ask
	h.wait(t, "an approval to wait in the room "+id, func() (string, bool) {
		waiting, err := h.store.Waiting(t.Context(), id)
		if err != nil || len(waiting) != 1 {
			return fmt.Sprintf("%d approvals and the error %v", len(waiting), err), false
		}
		ask = waiting[0]
		return "", true
	})
	return ask
}

// The run of the try of the origin that ended, as its profile keeps it
func (h *house) record(t *testing.T, profile, origin string) runner.Record {
	t.Helper()
	for _, record := range h.host.Recent(profile) {
		if record.Source == room.Source && record.Origin == origin {
			return record
		}
	}
	t.Fatalf("the runs of the profile %s that ended: expected one of the try %s, got none", profile, origin)
	return runner.Record{}
}

// Files handed to replies that are still in the folders of the profiles
func (h *house) handed(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, name := range []string{"default", "work", "home", "late"} {
		root := filepath.Join(h.config.ProfileDir(name), "cache", "documents", "rooms")
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				out = append(out, path)
			}
			return nil
		})
		fine(t, "looking for files handed to replies of the profile "+name, err)
	}
	return out
}

// Rooms live from the message of the person to the rest of its discussion through the store, the policy, the files and the runner
// host, with the agent of the test answering as each member: what a person reads in the log of each room, and how its work stands
func TestTheLifeOfTheRooms(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	first := h.hosted()
	t.Run("a message is answered by every member in turn, each reply between the events of its turn", func(t *testing.T) {
		talk := h.room(t, "talk")
		h.agent.will("talk", "ann", act{text: "A reader for the news."})
		h.agent.will("talk", "bob", act{text: "A map of the trains."})
		h.agent.will("talk", "cy", act{text: "A list of the birds."})
		h.say(t, "talk", "m1", "What should we build?")
		h.log(t, "talk", "once every member answered a message",
			"created",
			"user: What should we build?",
			"started ann g1", "ann: A reader for the news.", "settled ann",
			"started bob g1", "bob: A map of the trains.", "settled bob",
			"started cy g1", "cy: A list of the birds.", "settled cy",
			"rest: settled silent_round")
		h.quiet(t, "talk")
		runs := h.agent.runs("talk")
		if len(runs) != 3 {
			t.Fatalf("the runs the members of a room of three were given for one message: expected 3, got %d", len(runs))
		}
		for i, want := range []struct{ profile, read string }{{"default", "What should we build?"}, {"work", "A reader for the news."},
			{"home", "A map of the trains."}} {
			run := runs[i]
			equal(t, fmt.Sprintf("the profile of run %d of the room", i+1), run.Profile, want.profile)
			equal(t, "the source of the run of a member of "+run.Profile, run.Source, room.Source)
			equal(t, "the title of the run of a member of "+run.Profile, run.Title, "Room: "+talk.Name)
			equal(t, "the session the first run of a member of "+run.Profile+" names", run.Session, "")
			if !run.Hidden || run.Instructions == "" || run.Watch == nil {
				t.Errorf("the run of a member of %s: expected a hidden session, what a member is told of its room and a follower of what "+
					"it does, got hidden %t, %d bytes told and a follower %t", run.Profile, run.Hidden, len(run.Instructions), run.Watch != nil)
			}
			if !strings.Contains(run.Text, want.read) {
				t.Errorf("what the member of %s is sent: expected it to repeat %q, got %q", run.Profile, want.read, run.Text)
			}
		}
		tasks, err := h.store.Tasks(ctx, "talk")
		fine(t, "reading the replies of the room talk", err)
		equal(t, "the replies a room of three owed for one message", len(tasks), 3)
		for _, task := range tasks {
			count, _, session := h.agent.try(room.Origin(task.Identity, 1))
			equal(t, "how the reply of "+task.Work.Member+" stands once it was written", task.Status, room.Settled)
			equal(t, "how often the reply of "+task.Work.Member+" was run", count, 1)
			seated, err := h.store.Session(ctx, "talk", task.Work.Member)
			fine(t, "reading the session "+task.Work.Member+" answers in", err)
			if seated == "" || seated != session {
				t.Errorf("the session %s answers in: expected the one its reply ran in, %q, got %q", task.Work.Member, session, seated)
			}
		}
	})
	t.Run("a message that addresses a member is answered by that member, and a member a reply addresses answers next", func(t *testing.T) {
		h.room(t, "narrow")
		h.agent.will("narrow", "bob", act{text: "A map of the trains. @cy, what do you say?"})
		h.agent.will("narrow", "cy", act{text: "The trains, then."})
		h.say(t, "narrow", "m1", "@bob what should we build?")
		h.log(t, "narrow", "once the member addressed and the one its reply addressed answered",
			"created",
			"user: @bob what should we build?",
			"started bob g1", "bob: A map of the trains. @cy, what do you say?", "settled bob",
			"started cy g1", "cy: The trains, then.", "settled cy",
			"rest: settled silent_round")
		h.quiet(t, "narrow")
		runs := h.agent.runs("narrow")
		if len(runs) != 2 {
			t.Fatalf("the runs of a room whose message addressed one member, whose reply addressed another: expected 2, got %d", len(runs))
		}
		equal(t, "the profile of the member the person addressed", runs[0].Profile, "work")
		equal(t, "the profile of the member a reply addressed", runs[1].Profile, "home")
		if !strings.Contains(runs[0].Text, "The person addressed you directly") {
			t.Errorf("what a member the person addressed is sent: expected it told to answer, got %q", runs[0].Text)
		}
		if !strings.Contains(runs[1].Text, `reply with exactly "(pass)"`) {
			t.Errorf("what a member a reply addressed is sent: expected it told it may pass, got %q", runs[1].Text)
		}
	})
	t.Run("a member with nothing to add passes, and a round nobody posts in settles the discussion", func(t *testing.T) {
		h.room(t, "quiet")
		h.agent.will("quiet", "ann", act{text: "Ship it on Friday."})
		h.agent.will("quiet", "bob", act{text: "pass"})
		h.agent.will("quiet", "cy", act{text: " (Pass). "})
		h.say(t, "quiet", "m1", "Any objections?")
		want := []string{
			"created",
			"user: Any objections?",
			"started ann g1", "ann: Ship it on Friday.", "settled ann",
			"started bob g1", "passed bob",
			"started cy g1", "passed cy",
			"rest: settled silent_round"}
		h.log(t, "quiet", "once one member answered and two passed", want...)
		h.say(t, "quiet", "m2", "Then it is settled.")
		want = append(want,
			"user: Then it is settled.",
			"started ann g1", "passed ann",
			"started bob g1", "passed bob",
			"started cy g1", "passed cy",
			"rest: settled silent_round")
		h.log(t, "quiet", "once every member passed on a second message", want...)
		h.quiet(t, "quiet")
		runs := h.agent.runs("quiet")
		if len(runs) != 6 {
			t.Fatalf("the runs of a room of three after two messages: expected 6, got %d", len(runs))
		}
		seated, err := h.store.Session(ctx, "quiet", "ann")
		fine(t, "reading the session ann answers in", err)
		if seated == "" || runs[3].Session != seated {
			t.Errorf("the session the second run of a member names: expected the one its first reply ran in, %q, got %q", seated,
				runs[3].Session)
		}
	})
	t.Run("a discussion pauses at the most rounds and the most replies it may take, and goes on five times at most", func(t *testing.T) {
		// Takes back what the test set of how long a discussion goes, so the settings give it as long as they give any
		unset := func(key string) {
			if h.config.Holds(key) {
				fine(t, "taking back the setting "+key, h.config.Set(key, nil))
			}
		}
		t.Cleanup(func() {
			unset(roomsconfig.MaxRounds)
			unset(roomsconfig.MaxMessages)
		})
		fine(t, "giving a discussion one round", h.config.Set(roomsconfig.MaxRounds, 1))
		h.room(t, "caps")
		h.agent.keeps("caps", "ann", act{text: "Over to you, @bob."})
		h.agent.keeps("caps", "bob", act{text: "Back to you, @ann."})
		h.say(t, "caps", "m1", "@ann start us off")
		want := []string{
			"created",
			"user: @ann start us off",
			"started ann g1", "ann: Over to you, @bob.", "settled ann",
			"rest: bounded max_rounds"}
		h.log(t, "caps", "once its discussion took its one round", want...)
		pause, err := h.store.Pause(ctx, "caps", "")
		fine(t, "reading how a discussion that paused stands", err)
		if !pause.Paused || pause.Grants != 0 {
			t.Errorf("a discussion at its most rounds: expected it paused and never let go on, got paused %t after %d times", pause.Paused,
				pause.Grants)
		}
		for grant := 1; grant <= room.MaxContinues; grant++ {
			_, err := h.carryOn(t, "caps")
			fine(t, fmt.Sprintf("letting a discussion go on for the %d. time", grant), err)
			want = append(want,
				fmt.Sprintf("continued %d", grant),
				"started bob g1", "bob: Back to you, @ann.", "settled bob",
				"started ann g1", "ann: Over to you, @bob.", "settled ann",
				"rest: bounded max_rounds")
			h.log(t, "caps", fmt.Sprintf("once its discussion went on %d times", grant), want...)
		}
		_, err = h.carryOn(t, "caps")
		declined(t, "letting a discussion go on a sixth time", err, room.ErrInvalid)
		if err == nil || !strings.Contains(err.Error(), "5 times") {
			t.Errorf("letting a discussion go on a sixth time: expected it said that it went on 5 times already, got %v", err)
		}
		h.log(t, "caps", "after a sixth Continue was refused", want...)
		h.quiet(t, "caps")
		unset(roomsconfig.MaxRounds)
		fine(t, "giving a discussion one reply", h.config.Set(roomsconfig.MaxMessages, 1))
		h.room(t, "replies")
		h.agent.will("replies", "ann", act{text: "Here."})
		h.agent.will("replies", "bob", act{text: "Here too."})
		h.say(t, "replies", "m1", "Who is here?")
		want = []string{
			"created",
			"user: Who is here?",
			"started ann g1", "ann: Here.", "settled ann",
			"rest: bounded max_messages"}
		h.log(t, "replies", "once its discussion took its one reply", want...)
		_, err = h.carryOn(t, "replies")
		fine(t, "letting a discussion at its most replies go on", err)
		want = append(want,
			"continued 1",
			"started bob g1", "bob: Here too.", "settled bob",
			"rest: bounded max_messages")
		h.log(t, "replies", "once its discussion took one reply more", want...)
		h.quiet(t, "replies")
	})
	t.Run("a reply that fails is told in the log with why, and the round goes on past it", func(t *testing.T) {
		h.room(t, "fails")
		h.agent.will("fails", "ann", act{failure: "The provider answered with status 429: too many requests.", cause: "rate_limit"})
		h.agent.will("fails", "bob", act{text: "I can take it from here."})
		h.say(t, "fails", "m1", "Who can look into it?")
		want := []string{
			"created",
			"user: Who can look into it?",
			"started ann g1", "failed ann: rate_limit: The provider answered with status 429: too many requests.",
			"started bob g1", "bob: I can take it from here.", "settled bob",
			"started cy g1", "passed cy",
			"rest: settled silent_round"}
		h.log(t, "fails", "once the reply of one member failed", want...)
		failed := h.reply(t, "fails", "ann")
		equal(t, "how a reply that failed stands", failed.Status, room.Failed)
		if failed.Result == nil || failed.Result.Reason != "rate_limit" || failed.Result.Error == "" {
			t.Errorf("what is kept of a reply that failed: expected why it failed and the word rate_limit, got %+v", failed.Result)
		}
		h.say(t, "fails", "m2", "@cy are you there?")
		want = append(want,
			"user: @cy are you there?",
			"started cy g1", "failed cy: unknown: @cy was addressed directly and passed instead of answering.",
			"rest: settled silent_round")
		h.log(t, "fails", "once a member the person addressed passed", want...)
		h.quiet(t, "fails")
	})
	t.Run("a stop of the room stops the reply that runs with what it waits on, and the next message starts afresh", func(t *testing.T) {
		stops := h.room(t, "stops")
		h.agent.will("stops", "ann", act{confirm: "wipe", approved: "I wiped the notes.", text: "I left the notes."})
		h.say(t, "stops", "m1", "@ann clear the notes")
		h.asked(t, "stops")
		standing, _ := h.standing(t, "stops")
		if standing.Counts[room.Running] != 1 || standing.Asks != 1 || !standing.Held {
			t.Errorf("how a room stands whose reply waits on an approval: expected one reply running, one approval waiting and its lease "+
				"held, got %+v", standing)
		}
		running := h.reply(t, "stops", "ann")
		origin := room.Origin(running.Identity, 1)
		halt, reached, replayed, err := h.serving().Halt(ctx, stops.Binding(), "stop:one")
		fine(t, "stopping the work of a room", err)
		h.wake()
		equal(t, "the replies a stop reached", reached, 1)
		equal(t, "whether a stop asked for the first time was asked before", replayed, false)
		equal(t, "the event of a stop", line(halt), "stop stop:one")
		want := []string{
			"created",
			"user: @ann clear the notes",
			"started ann g1",
			"stop stop:one",
			"cancelled ann: stopped"}
		h.log(t, "stops", "once its work was stopped", want...)
		h.quiet(t, "stops")
		cancelled := h.reply(t, "stops", "ann")
		if cancelled.Status != room.Cancelled || cancelled.Cancel != "stop:one" {
			t.Errorf("a reply stopped as it ran: expected it cancelled under stop:one, got %s under %q", cancelled.Status, cancelled.Cancel)
		}
		waiting, err := h.store.Waiting(ctx, "stops")
		fine(t, "reading the approvals of a room whose work was stopped", err)
		equal(t, "the approvals that wait once the reply that asked was stopped", len(waiting), 0)
		ended := h.record(t, "default", origin)
		if ended.State != runner.Stopped || ended.Reply.Halt != runner.HaltAsked || ended.Reply.Failure != stopWhy {
			t.Errorf("the run of a reply a stop of its room stopped: expected it stopped for %q, got %s with %+v", stopWhy, ended.State,
				ended.Reply)
		}
		count, _, _ := h.agent.try(origin)
		equal(t, "how often a reply that was stopped was run", count, 1)
		_, reached, replayed, err = h.serving().Halt(ctx, stops.Binding(), "stop:one")
		fine(t, "stopping the work of a room again under the same id", err)
		if reached != 0 || !replayed {
			t.Errorf("a stop asked again under its id: expected the stop of before and no reply reached, got %d reached and before %t",
				reached, replayed)
		}
		h.agent.will("stops", "ann", act{text: "The notes are as they were."})
		h.say(t, "stops", "m2", "Never mind, leave them.")
		want = append(want,
			"user: Never mind, leave them.",
			"started ann g1", "ann: The notes are as they were.", "settled ann",
			"started bob g1", "passed bob",
			"started cy g1", "passed cy",
			"rest: settled silent_round")
		h.log(t, "stops", "once a message came after the stop", want...)
		h.quiet(t, "stops")
	})
	t.Run("an approval a member asks for is shown in the room, and its answer reaches the member", func(t *testing.T) {
		h.room(t, "asks")
		h.agent.will("asks", "bob", act{confirm: "wipe", approved: "I wiped the notes.", text: "I left the notes."})
		h.say(t, "asks", "m1", "@bob clear the notes")
		ask := h.asked(t, "asks")
		running := h.reply(t, "asks", "bob")
		seated, err := h.store.Session(ctx, "asks", "bob")
		fine(t, "reading the session bob answers in", err)
		if ask.Member != "bob" || ask.Task != running.Task || ask.Generation != 1 || ask.Session == "" || ask.Session != seated ||
			ask.Request == "" || ask.Choice != "" {
			t.Errorf("an approval a member asks for: expected the first try of the reply of bob to wait on it in its session %q, with no "+
				"answer, got %+v", seated, ask)
		}
		if ask.Command != "/wipe" || ask.Title != "Run /wipe?" || ask.Reason != wipes ||
			!slices.Equal(ask.Choices, []string{approvals.Once, approvals.Deny}) {
			t.Errorf("what an approval says in the room: expected /wipe under Run /wipe?, flagged %q, answered once or deny, got %+v", wipes,
				ask)
		}
		answered, err := h.store.Answer(ctx, "asks", "bob", ask.Task, ask.Generation, ask.Request, approvals.Once)
		fine(t, "answering an approval in the room", err)
		equal(t, "the answer an approval was given", answered.Choice, approvals.Once)
		h.wake()
		h.log(t, "asks", "once the approval its member asked for was given",
			"created",
			"user: @bob clear the notes",
			"started bob g1", "bob: I wiped the notes.", "settled bob",
			"rest: settled silent_round")
		h.quiet(t, "asks")
		waiting, err := h.store.Waiting(ctx, "asks")
		fine(t, "reading the approvals of a room whose reply ended", err)
		equal(t, "the approvals that wait once the reply that asked ended", len(waiting), 0)
	})
	t.Run("a file a reply names is kept in the room, and a file of a message is handed to the member it is for", func(t *testing.T) {
		h.room(t, "shares")
		report := filepath.Join(h.outside, "report.txt")
		fine(t, "writing the file a member shares", os.WriteFile(report, []byte("Seven of nine passed.\n"), 0o600))
		h.agent.will("shares", "cy", act{text: "Here is the report.\nMEDIA:" + report})
		h.say(t, "shares", "m1", "@cy share the report")
		want := []string{
			"created",
			"user: @cy share the report",
			"started cy g1", "cy: Here is the report. [report.txt]", "settled cy",
			"rest: settled silent_round"}
		h.log(t, "shares", "once a member shared a file", want...)
		posted, shared := h.events(t, "shares")[3].Payload.(room.Reply)
		if !shared || len(posted.Files) != 1 {
			t.Fatalf("the reply that shares a file: expected an event of a reply that lists one file, got %+v", posted)
		}
		file := posted.Files[0]
		if file.Name != "report.txt" || file.Kind != room.FileOther || file.Mime != "text/plain" || file.Size != 22 {
			t.Errorf("the file a reply shares as the room lists it: expected report.txt, a file of text of 22 bytes, got %+v", file)
		}
		for reader, who := range map[string]string{"": "whoever reads the room", "ann": "another member"} {
			kept, data, err := h.store.Fetch(ctx, "shares", file.ID, reader)
			fine(t, "reading the file a reply shared as "+who, err)
			if kept != file || string(data) != "Seven of nine passed.\n" {
				t.Errorf("the file a reply shared: expected %+v holding what the member wrote, got %+v holding %q", file, kept, data)
			}
		}
		brief, err := h.store.Put(ctx, room.Upload{Room: "shares", ID: "brief-1", Name: "brief.txt", Data: []byte("Ship on Friday.\n")})
		fine(t, "keeping the file of a message", err)
		h.agent.will("shares", "ann", act{text: "It says: ", reads: "brief.txt"})
		h.say(t, "shares", "m2", "@ann what does the brief say?", brief)
		want = append(want,
			"user: @ann what does the brief say? [brief.txt]",
			"started ann g1", "ann: It says: Ship on Friday.", "settled ann",
			"rest: settled silent_round")
		h.log(t, "shares", "once a member read the file of a message", want...)
		h.quiet(t, "shares")
		runs := h.agent.runs("shares")
		if len(runs) != 2 {
			t.Fatalf("the runs of a room after two messages that each addressed one member: expected 2, got %d", len(runs))
		}
		if handed := strings.Count(runs[1].Text, "[Shared attachment] file: "); handed != 2 {
			t.Errorf("the files a member is handed that read nothing of the room before: expected the one a reply shared and the one of "+
				"the message, got %d in %q", handed, runs[1].Text)
		}
		if left := h.handed(t); len(left) > 0 {
			t.Errorf("the files handed to a reply once it ended: expected none left in the folders of the profiles, got %v", left)
		}
	})
	t.Run("a room whose preparation fails three times is left alone until the person has it tried again", func(t *testing.T) {
		stalls := h.room(t, "stalls")
		// Another icebath ran the room for a while: it took the message, had ann answer with a file, and went before the reply was
		// written, the file no longer held for it
		other := h.takes(t, stalls.Binding(), "another-icebath", room.LeaseTTL)
		draft, err := policy.Say(stalls, "m1", person, "", "@ann share the notes", nil)
		fine(t, "wording a message", err)
		_, _, err = h.store.Append(ctx, draft)
		fine(t, "sending a message to a room another icebath runs", err)
		stalls = h.found(t, "stalls")
		shot, err := h.store.Snapshot(ctx, "stalls")
		fine(t, "reading what the policy reads of the room", err)
		decision, err := policy.Plan(stalls, shot, h.limits())
		fine(t, "planning the reply the room owes", err)
		equal(t, "what comes next for a room with a message nobody answered", decision.Kind, policy.Admit)
		owed, err := h.store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
		fine(t, "queueing the reply the room owes", err)
		try, err := h.store.Start(ctx, owed.Identity, other, owed.Cancels)
		fine(t, "starting the reply as another icebath", err)
		owed.Generation = try.Generation
		_, _, err = h.store.Append(ctx, policy.Started(stalls, owed))
		fine(t, "writing the start of the reply", err)
		notes, err := h.store.Put(ctx, room.Upload{Room: "stalls", ID: "notes-1", Name: "notes.txt", Data: []byte("Ship on Friday.\n")})
		fine(t, "keeping the file the reply shares", err)
		held := room.Commit{Room: "stalls", Event: policy.ReplyID(owed), Files: []string{notes.ID}, Shown: true}
		_, err = h.store.Commit(ctx, held)
		fine(t, "binding the file to the reply", err)
		_, err = h.store.Settle(ctx, try, "settle:elsewhere", room.Settled, room.Result{Text: "Here are the notes.",
			Files: []room.File{notes}})
		fine(t, "ending the reply as another icebath", err)
		released, err := h.store.Abort(ctx, "stalls", held.Event, held.Files)
		fine(t, "letting go of the file of a reply that is not written yet", err)
		equal(t, "the files let go of a reply that is not written yet", released, 1)
		fine(t, "letting go of the lease of the room as another icebath", h.store.Release(ctx, other))
		h.wake()
		refusal := "The file notes.txt is no longer held for this message. Attach it again, then send the message again."
		want := []string{
			"created",
			"user: @ann share the notes",
			"started ann g1",
			"outage: prepare_failed: Members could not be woken: " + refusal}
		h.log(t, "stalls", "once its preparation failed three times", want...)
		stall, err := h.store.Stalled(ctx, "stalls")
		fine(t, "reading how the preparation of a room stands", err)
		if !stall.Stalled || stall.Failures != room.StallAfter || stall.Error != refusal {
			t.Errorf("a room whose preparation failed three times: expected it stalled after %d failures for %q, got %+v", room.StallAfter,
				refusal, stall)
		}
		standing, _ := h.standing(t, "stalls")
		equal(t, "whether the standings tell a stalled room", standing.Stalled, true)
		again := fmt.Sprintf("%s%d", preparation, h.found(t, "stalls").Latest)
		_, err = h.serving().Retry(ctx, stalls.Binding(), again, 0, 0)
		declined(t, "having the preparation of a room tried again while what failed still fails", err, room.ErrFiles)
		_, err = h.serving().Retry(ctx, stalls.Binding(), preparation+"newest", 0, 0)
		declined(t, "having a preparation tried again that names no event of the log", err, room.ErrInvalid)
		stall, err = h.store.Stalled(ctx, "stalls")
		fine(t, "reading how the preparation of a room stands after a try that failed", err)
		equal(t, "whether a room is still stalled after a try that failed again", stall.Stalled, true)
		h.log(t, "stalls", "after a try of its preparation that failed again", want...)
		_, err = h.store.Commit(ctx, held)
		fine(t, "binding the file to the reply again", err)
		retried, err := h.serving().Retry(ctx, stalls.Binding(), again, 0, 0)
		fine(t, "having the preparation of a room tried again once what failed was mended", err)
		if retried != nil {
			t.Errorf("the task a preparation tried again gives: expected none, got %+v", retried)
		}
		h.wake()
		want = append(want,
			"ann: Here are the notes. [notes.txt]", "settled ann",
			"rest: settled silent_round")
		h.log(t, "stalls", "once its preparation went well again", want...)
		stall, err = h.store.Stalled(ctx, "stalls")
		fine(t, "reading how the preparation of a room stands once it went well", err)
		if stall.Stalled || stall.Failures != 0 {
			t.Errorf("a room whose preparation went well again: expected its failures forgotten, got %+v", stall)
		}
		_, err = h.serving().Retry(ctx, stalls.Binding(), again, 0, 0)
		declined(t, "having the preparation of a room tried again that is not stalled", err, room.ErrTransition)
		h.quiet(t, "stalls")
	})
	t.Run("a reply that could not be started is put off, tried again when the person says so, or let go", func(t *testing.T) {
		defers := h.room(t, "defers", room.Member{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"},
			room.Member{ID: "dee", Profile: "late", Handle: "dee"}, room.Member{ID: "gus", Profile: "gone", Handle: "gus"})
		h.agent.will("defers", "ann", act{text: "Here."})
		h.say(t, "defers", "m1", "Roll call.")
		want := []string{
			"created",
			"user: Roll call.",
			"started ann g1", "ann: Here.", "settled ann",
			"started dee g1", "deferred dee g1: There is no profile named late, so the run did not start.",
			"started gus g1", "deferred gus g1: There is no profile named gone, so the run did not start.",
			"rest: settled silent_round"}
		h.log(t, "defers", "once two of its members could not be started", want...)
		h.wait(t, "the room defers to have two replies put off and no icebath holding it", func() (string, bool) {
			standing, _ := h.standing(t, "defers")
			return fmt.Sprintf("%+v", standing), standing.Counts[room.Deferred] == 2 && !standing.Held
		})
		late := h.reply(t, "defers", "dee")
		equal(t, "how a reply that could not be started stands", late.Status, room.Deferred)
		fine(t, "making the profile late", os.MkdirAll(h.config.ProfileDir("late"), 0o700))
		h.agent.will("defers", "dee", act{text: "Sorry, I am late."})
		retried, err := h.serving().Retry(ctx, defers.Binding(), late.Task, 0, 0)
		fine(t, "having a reply that was put off tried again", err)
		h.wake()
		if retried == nil || retried.Status != room.Queued {
			t.Errorf("a reply that was put off once it is tried again: expected it queued, got %+v", retried)
		}
		want = append(want, "started dee g2", "dee: Sorry, I am late.", "settled dee")
		h.log(t, "defers", "once a reply that was put off was tried again", want...)
		for origin, count := range h.agent.origins("defers") {
			equal(t, "how often the try "+origin+" was run", count, 1)
		}
		away := h.reply(t, "defers", "gus")
		discarded, err := h.serving().Discard(ctx, defers.Binding(), away.Task, 0, 0)
		fine(t, "letting go of a reply that was put off", err)
		h.wake()
		if discarded.Status != room.Cancelled || discarded.Cancel != "discard:1" {
			t.Errorf("a reply that was let go: expected it cancelled under discard:1, got %s under %q", discarded.Status, discarded.Cancel)
		}
		want = append(want, "cancelled gus: stopped")
		h.log(t, "defers", "once a reply that was put off was let go", want...)
		twice, err := h.serving().Discard(ctx, defers.Binding(), away.Task, 0, 0)
		fine(t, "letting go of a reply that was let go already", err)
		equal(t, "how a reply let go twice stands", twice.Status, room.Cancelled)
		_, err = h.serving().Retry(ctx, defers.Binding(), away.Task, 0, 0)
		declined(t, "having a reply tried again that was let go", err, room.ErrTransition)
		h.quiet(t, "defers")
	})
	t.Run("an icebath that stops puts its running reply back in the queue, and the next takes its rooms over", func(t *testing.T) {
		h.room(t, "moves")
		place := park()
		h.agent.will("moves", "ann", act{hold: place}, act{text: "Thought it over."})
		h.say(t, "moves", "m1", "@ann think it over")
		h.reaches(t, place, "the reply of ann in the room moves to run")
		h.closes(t, first)
		waiting := h.reply(t, "moves", "ann")
		if waiting.Status != room.Queued || waiting.Generation != 1 {
			t.Errorf("a reply that ran as its icebath stopped: expected it back in the queue after one try, got %s after %d",
				waiting.Status, waiting.Generation)
		}
		_, taken, err := h.store.Lease(ctx, "moves")
		fine(t, "reading the lease of a room whose icebath stopped", err)
		equal(t, "whether an icebath that stopped still holds its room", taken, false)
		want := []string{
			"created",
			"user: @ann think it over",
			"started ann g1"}
		h.log(t, "moves", "once the icebath that ran its reply stopped", want...)
		// A reply an icebath that is gone left running: its lease runs out, and nothing tells how the reply ended
		lost := h.room(t, "lost")
		draft, err := policy.Say(lost, "m1", person, "", "@bob are you there?", nil)
		fine(t, "wording a message", err)
		_, _, err = h.store.Append(ctx, draft)
		fine(t, "sending a message to a room", err)
		lost = h.found(t, "lost")
		shot, err := h.store.Snapshot(ctx, "lost")
		fine(t, "reading what the policy reads of the room", err)
		decision, err := policy.Plan(lost, shot, h.limits())
		fine(t, "planning the reply the room owes", err)
		equal(t, "what comes next for a room with a message nobody answered", decision.Kind, policy.Admit)
		owed, err := h.store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
		fine(t, "queueing the reply the room owes", err)
		dead := h.takes(t, lost.Binding(), "an-icebath-that-died", 300*time.Millisecond)
		try, err := h.store.Start(ctx, owed.Identity, dead, owed.Cancels)
		fine(t, "starting the reply as an icebath about to die", err)
		owed.Generation = try.Generation
		_, _, err = h.store.Append(ctx, policy.Started(lost, owed))
		fine(t, "writing the start of the reply", err)
		second := h.another()
		want = append(want,
			"started ann g2", "ann: Thought it over.", "settled ann",
			"rest: settled silent_round")
		h.log(t, "moves", "once another icebath took it over", want...)
		before, _, session := h.agent.try(room.Origin(waiting.Identity, 1))
		after, _, resumed := h.agent.try(room.Origin(waiting.Identity, 2))
		if before != 1 || after != 1 || session == "" || resumed != session {
			t.Errorf("a reply started again by the icebath that took its room over: expected each try run once, the second in the "+
				"session of the first, %q, got %d and %d runs, the second in %q", session, before, after, resumed)
		}
		h.log(t, "lost", "once nothing was found of the reply an icebath that died left running",
			"created",
			"user: @bob are you there?",
			"started bob g1", "deferred bob g1: "+unknownWhy,
			"rest: settled silent_round")
		unknown := h.reply(t, "lost", "bob")
		equal(t, "how a reply stands that an icebath that died left running", unknown.Status, room.Deferred)
		count, _, _ := h.agent.try(room.Origin(unknown.Identity, 1))
		equal(t, "how often this icebath ran the try an icebath that died had started", count, 0)
		h.agent.will("lost", "bob", act{text: "I am here."})
		retried, err := second.Retry(ctx, lost.Binding(), unknown.Task, 0, 0)
		fine(t, "having a reply tried again that an icebath that died left running", err)
		h.wake()
		if retried == nil || retried.Status != room.Queued {
			t.Errorf("a reply nothing was found of once it is tried again: expected it queued, got %+v", retried)
		}
		h.log(t, "lost", "once the reply was tried again",
			"created",
			"user: @bob are you there?",
			"started bob g1", "deferred bob g1: "+unknownWhy,
			"rest: settled silent_round",
			"started bob g2", "bob: I am here.", "settled bob")
		h.quiet(t, "moves")
		h.quiet(t, "lost")
	})
	t.Run("two icebaths over the same rooms never run the same reply", func(t *testing.T) {
		third := h.another()
		rooms := []string{"pair-1", "pair-2", "pair-3", "pair-4", "pair-5", "pair-6"}
		for _, id := range rooms {
			h.room(t, id)
			for _, member := range []string{"ann", "bob", "cy"} {
				h.agent.will(id, member, act{text: "Said by " + member + "."})
			}
		}
		for _, id := range rooms {
			h.say(t, id, "m1", "Count off.")
		}
		for _, id := range rooms {
			h.log(t, id, "once two icebaths looked at it",
				"created",
				"user: Count off.",
				"started ann g1", "ann: Said by ann.", "settled ann",
				"started bob g1", "bob: Said by bob.", "settled bob",
				"started cy g1", "cy: Said by cy.", "settled cy",
				"rest: settled silent_round")
			calls := h.agent.origins(id)
			equal(t, "the tries run of the replies of the room "+id, len(calls), 3)
			for origin, count := range calls {
				equal(t, "how often the try "+origin+" was run", count, 1)
			}
			tasks, err := h.store.Tasks(ctx, id)
			fine(t, "reading the replies of the room "+id, err)
			for _, task := range tasks {
				if task.Status != room.Settled || task.Generation != 1 {
					t.Errorf("the reply of %s in the room %s: expected it settled at its first try, got %s after %d", task.Work.Member, id,
						task.Status, task.Generation)
				}
			}
			h.quiet(t, id)
		}
		h.closes(t, third)
	})
	t.Run("a profile whose folder moves has its reply stopped and put back, and none started for a while", func(t *testing.T) {
		h.room(t, "holds")
		place := park()
		h.agent.will("holds", "cy", act{hold: place}, act{text: "It came."})
		h.say(t, "holds", "m1", "@cy wait for it")
		h.reaches(t, place, "the reply of cy in the room holds to run")
		running := h.reply(t, "holds", "cy")
		asked := time.Now()
		fine(t, "stopping the replies of the members of the profile home", h.serving().Stop("home"))
		h.log(t, "holds", "once the reply of a profile that moved was started again",
			"created",
			"user: @cy wait for it",
			"started cy g1",
			"started cy g2", "cy: It came.", "settled cy",
			"rest: settled silent_round")
		before, _, _ := h.agent.try(room.Origin(running.Identity, 1))
		after, began, _ := h.agent.try(room.Origin(running.Identity, 2))
		if before != 1 || after != 1 {
			t.Errorf("the tries of a reply whose profile moved: expected each run once, got %d and %d", before, after)
		}
		if waited := began.Sub(asked); waited < heldFor {
			t.Errorf("how long no reply of a profile that moved is started: expected %s at least, got %s", heldFor, waited)
		}
		h.quiet(t, "holds")
	})
	t.Run("nothing is left behind once every room is at rest", func(t *testing.T) {
		h.wait(t, "every room to have nothing going on", func() (string, bool) {
			standings, err := h.store.Standings(ctx)
			return fmt.Sprintf("%+v and the error %v", standings, err), err == nil && len(standings) == 0
		})
		if left := h.handed(t); len(left) > 0 {
			t.Errorf("the files handed to replies: expected none left in the folders of the profiles, got %v", left)
		}
		if unsaid := h.agent.unsaid(); len(unsaid) > 0 {
			t.Errorf("what the members were set to do: expected all of it done, got some left for %v", unsaid)
		}
	})
}
