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

// The test runtimes use short waits in place of the long production waits. lookEvery is the pause between two looks at idle rooms,
// lostFor is how long a lost reply waits for its run record, and heldFor is how long the runtime waits before it starts a new reply for
// a profile with a moving folder
const (
	lookEvery = 20 * time.Millisecond
	lostFor   = 150 * time.Millisecond
	heldFor   = 300 * time.Millisecond
)

// patience is how long the test waits for the rooms to reach the expected state, and glance is the pause between two checks
const (
	patience = 30 * time.Second
	glance   = 5 * time.Millisecond
)

// wipes is the reason that a member gives the user for the command it wants approved
const wipes = "It removes the room notes."

// person is the user who sends the test messages
var person = room.Actor{Kind: room.ActorUser, ID: "local", Name: "Nick", Profile: "default"}

// keeper is the owner stamp of the test rooms. The runtime works only on rooms that have an owner
const keeper = "uid:1000"

// parked is a point where a run waits until the test releases it or the run stops
type parked struct {
	// reached closes when the run arrives, and the test closes release to let the run continue
	reached, release chan struct{}
}

func park() *parked {
	return &parked{reached: make(chan struct{}), release: make(chan struct{})}
}

// act is the script for one run by a member on its profile
type act struct {
	// text is the answer. A failing run gives the failure message in failure and the failure kind in cause instead
	text, failure, cause string
	// hold is the point where the run waits before it answers. It is nil when the run answers at once
	hold *parked
	// confirm is a command that the member asks the user to approve before it answers. When the user approves the command, the member
	// answers with approved. Otherwise it answers with text
	confirm, approved string
	// reads is the base name of a file shared with the member. The member finds the file in its prompt and appends the file content to
	// its answer. When reads is empty, the member answers without a file
	reads string
}

// scripted is the test agent in place of the real agent. It creates a session when a run has no session, the same way the real agent
// does, and each member follows the acts that the test set
type scripted struct {
	host *runner.Runner
	gate *approvals.Approvals
	// seats maps each profile to the member that the profile plays in the test rooms
	seats map[string]string

	mu sync.Mutex
	// next queues the acts for the next runs by room and member, oldest first, and always is the act a member repeats when its queue
	// is empty. A member with no act passes
	next   map[string][]act
	always map[string]act
	// drove lists the driven runs in start order. For each try origin, calls counts the drives, began records the last start time and
	// ran records the session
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
		// The script reports every change in the session prompts to the run watcher, the same way the real agent does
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
		// Each file shared with a member arrives in the member prompt on a line with the file path
		var data []byte
		err := fmt.Errorf("it did not receive a file named %s", does.reads)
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

// will queues acts for the next runs by the member in the room, after any acts queued earlier
func (s *scripted) will(id, member string, acts ...act) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next[id+"/"+member] = append(s.next[id+"/"+member], acts...)
}

// keeps sets the act that the member in the room repeats on every run with an empty queue
func (s *scripted) keeps(id, member string, does act) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.always[id+"/"+member] = does
}

// runs lists the runs by members in the room, in start order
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

// origins counts the drives for each reply try in the room, by run origin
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

// try returns the drive count for the try with this origin, its last start time and its session
func (s *scripted) try(origin string) (int, time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[origin], s.began[origin], s.ran[origin]
}

// unsaid lists, by room and member, the members with queued acts that never ran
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

// house is one icebath for the test: settings in a test folder with a profile for each member, the hosts for a rooms runtime, the room
// store, and the scripted agent in place of the real agent
type house struct {
	// top is the test that owns the house. Its end closes everything the house runs
	top    *testing.T
	config *config.Config
	host   *runner.Runner
	shells *terminal.Terminal
	gate   *approvals.Approvals
	points *hooks.Hooks
	tools  *tools.Registry
	store  *room.Store
	agent  *scripted
	// outside is a test folder apart from the settings, for files that members share
	outside string

	mu sync.Mutex
	// runtimes lists the runtimes that look at the rooms now. The user reaches the first runtime in the list
	runtimes []*Runtime
}

// build sets up a house in a test folder the way icebath sets itself up, with the profiles default, work and home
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
	fine(t, "loading the test settings", cfg.Load())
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

// runtime makes a runtime over the house with the short test waits
func (h *house) runtime() *Runtime {
	r := New(h.config, h.store, h.host, h.shells, h.gate, h.points, nil, Helpers{})
	r.idle, r.grace, r.holdFor = lookEvery, lostFor, heldFor
	h.mu.Lock()
	h.runtimes = append(h.runtimes, r)
	h.mu.Unlock()
	return r
}

// hosted starts a runtime the way icebath starts its rooms runtime: it registers the runtime with the runner host. The host starts the
// runtime along with everything else that runs while icebath runs, and closes the runtime when icebath stops
func (h *house) hosted() *Runtime {
	r := h.runtime()
	h.host.Register(r)
	h.host.Start(h.top.Context())
	return r
}

// another starts a second runtime over the same rooms, like another icebath on this computer, and keeps it checking the rooms until the
// test ends
func (h *house) another() *Runtime {
	r := h.runtime()
	go r.Start(h.top.Context(), h.host)
	h.top.Cleanup(func() { r.Close() })
	return r
}

// closes closes the runtime the way icebath closes it at shutdown, so the runtime stops looking at the rooms
func (h *house) closes(t *testing.T, r *Runtime) {
	t.Helper()
	fine(t, "closing a rooms runtime", r.Close())
	h.mu.Lock()
	h.runtimes = slices.DeleteFunc(h.runtimes, func(each *Runtime) bool { return each == r })
	h.mu.Unlock()
}

// serving returns the runtime that the user reaches, which is the first runtime still looking at the rooms
func (h *house) serving() *Runtime {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runtimes[0]
}

// wake makes every runtime look at the rooms now
func (h *house) wake() {
	h.mu.Lock()
	all := slices.Clone(h.runtimes)
	h.mu.Unlock()
	for _, r := range all {
		r.Wake()
	}
}

// limits returns the discussion limits from the house settings: the rounds and the messages before a discussion pauses
func (h *house) limits() policy.Limits {
	return policy.Limits{Rounds: h.config.GetInt(roomsconfig.MaxRounds), Messages: h.config.GetInt(roomsconfig.MaxMessages)}
}

// fine stops the test with a failure when err is not nil
func fine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// declined records a test failure unless err is the expected refusal
func declined(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: expected the refusal %q, got %v", what, want, err)
	}
}

// equal records a test failure when got differs from want
func equal[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// wait calls look until it reports success, and stops the test with the last value from look when the deadline passes first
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

// reaches waits until a run arrives at its parking point
func (h *house) reaches(t *testing.T, place *parked, what string) {
	t.Helper()
	select {
	case <-place.reached:
	case <-time.After(patience):
		t.Fatalf("%s: expected it within %s, but the run never arrived", what, patience)
	}
}

// trio returns the three default members for a test room
func trio() []room.Member {
	return []room.Member{{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"}, {ID: "bob", Profile: "work", Handle: "bob"},
		{ID: "cy", Profile: "home", Handle: "cy"}}
}

// room creates a test room with the given id and members, owned by the keeper as a room the user makes is. When no member is given,
// the room seats the trio
func (h *house) room(t *testing.T, id string, members ...room.Member) room.Room {
	t.Helper()
	if len(members) == 0 {
		members = trio()
	}
	seated, err := policy.Seat(members, nil)
	fine(t, "seating the members for room "+id, err)
	made, fresh, err := h.store.Create(t.Context(), room.Spec{ID: id, Name: "Room " + id, Members: seated,
		Owner: &room.OwnerClaim{Epoch: 1, Actor: keeper}})
	fine(t, "making the room "+id, err)
	if !fresh {
		t.Fatalf("making the room %s: expected a new room, got an existing room", id)
	}
	return made
}

// found reads the current room from the store
func (h *house) found(t *testing.T, id string) room.Room {
	t.Helper()
	found, err := h.store.Room(t.Context(), id, false)
	fine(t, "reading the room "+id, err)
	return found
}

// nudge does what the service does after the user advances a room: it clears the room stall, prepares the room at once and wakes the
// runtimes. It leaves a preparation that found the room busy to the next look, the same way the service does
func (h *house) nudge(t *testing.T, binding room.Binding, after string) {
	t.Helper()
	fine(t, "clearing the stall for room "+binding.Room+" after "+after, h.store.Unstall(t.Context(), binding.Room))
	if err := h.serving().Prepare(t.Context(), binding, false); err != nil && !passing(err) {
		t.Errorf("preparing the room %s after %s failed: %v", binding.Room, after, err)
	}
	h.wake()
}

// say sends a user message to the room the way the service does: it binds the files to the message event, writes the event and
// advances the room
func (h *house) say(t *testing.T, id, client, text string, files ...room.File) room.Event {
	t.Helper()
	ctx := t.Context()
	found := h.found(t, id)
	draft, err := policy.Say(found, client, person, "", text, files)
	fine(t, "wording the message "+client+" for room "+id, err)
	if len(files) > 0 {
		ids := make([]string, len(files))
		for i, file := range files {
			ids[i] = file.ID
		}
		_, err := h.store.Commit(ctx, room.Commit{Room: id, Event: draft.ID, Files: ids, Shown: true})
		fine(t, "binding the files to message "+client+" in room "+id, err)
	}
	said, _, err := h.store.Append(ctx, draft)
	fine(t, "sending the message "+client+" to the room "+id, err)
	h.nudge(t, found.Binding(), "a message")
	return said
}

// carryOn continues the last paused discussion in the room the way the service does: it fences the event on the log state it read,
// reads the pause again when another write reached the log first, and advances the room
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
		h.nudge(t, found.Binding(), "a discussion was continued")
		return written, nil
	}
	return room.Event{}, room.ErrChanged
}

// events returns every event in the room log, oldest first
func (h *house) events(t *testing.T, id string) []room.Event {
	t.Helper()
	var out []room.Event
	for after := int64(0); ; {
		page, err := h.store.Events(t.Context(), id, after, room.PageLimit, false)
		fine(t, "reading the log for room "+id, err)
		out = append(out, page.Events...)
		if !page.More {
			return out
		}
		after = page.Cursor
	}
}

// listed returns the file names that an event lists, in the bracket form that ends a log line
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

// line words one log event the way a user reads it: who did what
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

// lines returns the room log the way a user reads it, with one line for each event
func (h *house) lines(t *testing.T, id string) []string {
	t.Helper()
	var out []string
	for _, event := range h.events(t, id) {
		out = append(out, line(event))
	}
	return out
}

// log waits until the room log matches the expected lines. It stops the test at once when the log departs from the start of the
// expected lines, because no later event can repair the difference, and it stops the test when the log does not reach the last
// expected line in time
func (h *house) log(t *testing.T, id, when string, want ...string) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for {
		got := h.lines(t, id)
		switch {
		case slices.Equal(got, want):
			return
		case len(got) > len(want) || !slices.Equal(got, want[:len(got)]):
			t.Fatalf("room %s log %s: expected\n  %s\ngot\n  %s", id, when, strings.Join(want, "\n  "), strings.Join(got, "\n  "))
		case time.Now().After(deadline):
			t.Fatalf("room %s log %s: expected within %s\n  %s\ngot only\n  %s", id, when, patience,
				strings.Join(want, "\n  "), strings.Join(got, "\n  "))
		}
		time.Sleep(glance)
	}
}

// standing returns the work state of the room, or false when the room is idle
func (h *house) standing(t *testing.T, id string) (room.Standing, bool) {
	t.Helper()
	standings, err := h.store.Standings(t.Context())
	fine(t, "reading the room standings", err)
	standing, there := standings[id]
	return standing, there
}

// quiet waits until the room is idle: no reply is waiting, running or deferred, no approval is waiting, and no icebath has the room
// lease
func (h *house) quiet(t *testing.T, id string) {
	t.Helper()
	h.wait(t, "room "+id+" to become idle", func() (string, bool) {
		standing, there := h.standing(t, id)
		return fmt.Sprintf("%+v", standing), !there
	})
}

// takes acquires the room lease the way another icebath process does, after the current lease holder releases it
func (h *house) takes(t *testing.T, binding room.Binding, process string, ttl time.Duration) room.Lease {
	t.Helper()
	var lease room.Lease
	h.wait(t, "the lease on room "+binding.Room+" to be free for "+process, func() (string, bool) {
		var err error
		lease, err = h.store.Acquire(t.Context(), binding, process, ttl)
		if err != nil && !errors.Is(err, room.ErrLeaseHeld) {
			t.Fatalf("taking the lease for room %s as %s failed: %v", binding.Room, process, err)
		}
		return "the lease still belongs to another icebath", err == nil
	})
	return lease
}

// reply returns the newest reply task that the room owes or owed the member
func (h *house) reply(t *testing.T, id, member string) room.Task {
	t.Helper()
	tasks, err := h.store.Tasks(t.Context(), id)
	fine(t, "reading the replies in room "+id, err)
	for _, task := range slices.Backward(tasks) {
		if task.Work.Member == member {
			return task
		}
	}
	t.Fatalf("room %s replies: expected a reply from %s among %d replies", id, member, len(tasks))
	return room.Task{}
}

// asked waits until exactly one approval is waiting in the room and returns that approval
func (h *house) asked(t *testing.T, id string) room.Ask {
	t.Helper()
	var ask room.Ask
	h.wait(t, "one approval waiting in room "+id, func() (string, bool) {
		waiting, err := h.store.Waiting(t.Context(), id)
		if err != nil || len(waiting) != 1 {
			return fmt.Sprintf("%d approvals and the error %v", len(waiting), err), false
		}
		ask = waiting[0]
		return "", true
	})
	return ask
}

// record returns the run record that the profile keeps for the ended try with this origin
func (h *house) record(t *testing.T, profile, origin string) runner.Record {
	t.Helper()
	for _, record := range h.host.Recent(profile) {
		if record.Source == room.Source && record.Origin == origin {
			return record
		}
	}
	t.Fatalf("ended runs for profile %s: expected a record for try %s", profile, origin)
	return runner.Record{}
}

// Lists the files given to replies that are still in the profile folders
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
		fine(t, "looking for files given to replies in profile "+name, err)
	}
	return out
}

// TestTheLifeOfTheRooms runs live rooms from a user message to the end of its discussion through the store, the policy, the files and
// the runner host, with the scripted agent answering for each member. It checks what a user reads in each room log and the work state
// in each room
func TestTheLifeOfTheRooms(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	first := h.hosted()
	t.Run("every member answers a message in turn, with each reply between its start and settle events", func(t *testing.T) {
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
			t.Fatalf("runs for one message in a three-member room: expected 3, got %d", len(runs))
		}
		for i, want := range []struct{ profile, read string }{{"default", "What should we build?"}, {"work", "A reader for the news."},
			{"home", "A map of the trains."}} {
			run := runs[i]
			equal(t, fmt.Sprintf("profile for room run %d", i+1), run.Profile, want.profile)
			equal(t, "run source for profile "+run.Profile, run.Source, room.Source)
			equal(t, "run title for profile "+run.Profile, run.Title, "Room: "+talk.Name)
			equal(t, "session named in the first run for profile "+run.Profile, run.Session, "")
			if !run.Hidden || run.Instructions == "" || run.Watch == nil {
				t.Errorf("run for profile %s: expected a hidden session, room instructions for the member and a run watcher, got hidden %t, "+
					"%d bytes in the instructions and watcher %t", run.Profile, run.Hidden, len(run.Instructions), run.Watch != nil)
			}
			if !strings.Contains(run.Text, want.read) {
				t.Errorf("text sent to the member on profile %s: expected it to repeat %q, got %q", run.Profile, want.read, run.Text)
			}
		}
		tasks, err := h.store.Tasks(ctx, "talk")
		fine(t, "reading the replies in room talk", err)
		equal(t, "replies owed by a three-member room for one message", len(tasks), 3)
		for _, task := range tasks {
			count, _, session := h.agent.try(room.Origin(task.Identity, 1))
			equal(t, "written reply status for "+task.Work.Member, task.Status, room.Settled)
			equal(t, "run count for the reply from "+task.Work.Member, count, 1)
			seated, err := h.store.Session(ctx, "talk", task.Work.Member)
			fine(t, "reading the answer session for "+task.Work.Member, err)
			if seated == "" || seated != session {
				t.Errorf("answer session for %s: expected the session for its reply run, %q, got %q", task.Work.Member, session, seated)
			}
		}
	})
	t.Run("the member that a message addresses answers it, and the member that the reply addresses answers next", func(t *testing.T) {
		h.room(t, "narrow")
		h.agent.will("narrow", "bob", act{text: "A map of the trains. @cy, what do you say?"})
		h.agent.will("narrow", "cy", act{text: "The trains, then."})
		h.say(t, "narrow", "m1", "@bob what should we build?")
		h.log(t, "narrow", "once the addressed member and the member that its reply addressed answered",
			"created",
			"user: @bob what should we build?",
			"started bob g1", "bob: A map of the trains. @cy, what do you say?", "settled bob",
			"started cy g1", "cy: The trains, then.", "settled cy",
			"rest: settled silent_round")
		h.quiet(t, "narrow")
		runs := h.agent.runs("narrow")
		if len(runs) != 2 {
			t.Fatalf("runs when the message addresses one member and that reply addresses another: expected 2, got %d", len(runs))
		}
		equal(t, "profile for the member that the user addressed", runs[0].Profile, "work")
		equal(t, "profile for the member that a reply addressed", runs[1].Profile, "home")
		if !strings.Contains(runs[0].Text, "The user addressed you directly") {
			t.Errorf("text sent to the member that the user addressed: expected an instruction to answer, got %q", runs[0].Text)
		}
		if !strings.Contains(runs[1].Text, `reply with exactly "(pass)"`) {
			t.Errorf("text sent to the member that a reply addressed: expected permission to pass, got %q", runs[1].Text)
		}
	})
	t.Run("a member with nothing to add passes, and a round without posts settles the discussion", func(t *testing.T) {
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
			t.Fatalf("runs in a three-member room after two messages: expected 6, got %d", len(runs))
		}
		seated, err := h.store.Session(ctx, "quiet", "ann")
		fine(t, "reading the answer session for ann", err)
		if seated == "" || runs[3].Session != seated {
			t.Errorf("session named in the second run for a member: expected the session for its first reply, %q, got %q", seated,
				runs[3].Session)
		}
	})
	t.Run("a discussion pauses at the round limit and at the reply limit, and continues five times at most", func(t *testing.T) {
		// unset removes a discussion limit that the test set, so the default limit applies again
		unset := func(key string) {
			if h.config.Holds(key) {
				fine(t, "clearing the setting "+key, h.config.Set(key, nil))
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
		h.log(t, "caps", "once the discussion used its one round", want...)
		pause, err := h.store.Pause(ctx, "caps", "")
		fine(t, "reading the state of a paused discussion", err)
		if !pause.Paused || pause.Grants != 0 {
			t.Errorf("discussion at its round limit: expected it paused with no continuation, got paused %t with %d continuations",
				pause.Paused, pause.Grants)
		}
		for grant := 1; grant <= room.MaxContinues; grant++ {
			_, err := h.carryOn(t, "caps")
			fine(t, fmt.Sprintf("continuing a discussion for the %d. time", grant), err)
			want = append(want,
				fmt.Sprintf("continued %d", grant),
				"started bob g1", "bob: Back to you, @ann.", "settled bob",
				"started ann g1", "ann: Over to you, @bob.", "settled ann",
				"rest: bounded max_rounds")
			h.log(t, "caps", fmt.Sprintf("once the discussion continued %d times", grant), want...)
		}
		_, err = h.carryOn(t, "caps")
		declined(t, "continuing a discussion a sixth time", err, room.ErrInvalid)
		if err == nil || !strings.Contains(err.Error(), "5 times") {
			t.Errorf("continuing a discussion a sixth time: expected an error saying that it already continued 5 times, got %v", err)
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
		h.log(t, "replies", "once the discussion used its one reply", want...)
		_, err = h.carryOn(t, "replies")
		fine(t, "continuing a discussion at its reply limit", err)
		want = append(want,
			"continued 1",
			"started bob g1", "bob: Here too.", "settled bob",
			"rest: bounded max_messages")
		h.log(t, "replies", "once the discussion used one more reply", want...)
		h.quiet(t, "replies")
	})
	t.Run("the log records a failed reply with its reason, and the round continues past the failure", func(t *testing.T) {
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
		h.log(t, "fails", "once the reply from one member failed", want...)
		failed := h.reply(t, "fails", "ann")
		equal(t, "status of a failed reply", failed.Status, room.Failed)
		if failed.Result == nil || failed.Result.Reason != "rate_limit" || failed.Result.Error == "" {
			t.Errorf("stored result for a failed reply: expected the reason rate_limit and an error message, got %+v", failed.Result)
		}
		h.say(t, "fails", "m2", "@cy are you there?")
		want = append(want,
			"user: @cy are you there?",
			"started cy g1", "failed cy: unknown: @cy was addressed directly and passed instead of answering.",
			"rest: settled silent_round")
		h.log(t, "fails", "once the member that the user addressed passed", want...)
		h.quiet(t, "fails")
	})
	t.Run("a room stop cancels the running reply and its pending approval, and the next message starts the work again", func(t *testing.T) {
		stops := h.room(t, "stops")
		h.agent.will("stops", "ann", act{confirm: "wipe", approved: "I wiped the notes.", text: "I left the notes."})
		h.say(t, "stops", "m1", "@ann clear the notes")
		h.asked(t, "stops")
		standing, _ := h.standing(t, "stops")
		if standing.Counts[room.Running] != 1 || standing.Asks != 1 || !standing.Held {
			t.Errorf("room state while its reply waits for an approval: expected one running reply, one waiting approval and a held "+
				"lease, got %+v", standing)
		}
		running := h.reply(t, "stops", "ann")
		origin := room.Origin(running.Identity, 1)
		halt, reached, replayed, err := h.serving().Halt(ctx, stops.Binding(), "stop:one")
		fine(t, "stopping the room work", err)
		h.wake()
		equal(t, "replies reached by the stop", reached, 1)
		equal(t, "replay flag for a first stop request", replayed, false)
		equal(t, "stop event", line(halt), "stop stop:one")
		want := []string{
			"created",
			"user: @ann clear the notes",
			"started ann g1",
			"stop stop:one",
			"cancelled ann: stopped"}
		h.log(t, "stops", "once the room work stopped", want...)
		h.quiet(t, "stops")
		cancelled := h.reply(t, "stops", "ann")
		if cancelled.Status != room.Cancelled || cancelled.Cancel != "stop:one" {
			t.Errorf("reply stopped while running: expected it cancelled under stop:one, got %s under %q", cancelled.Status, cancelled.Cancel)
		}
		waiting, err := h.store.Waiting(ctx, "stops")
		fine(t, "reading the approvals in a stopped room", err)
		equal(t, "approvals still waiting after the stop cancelled the asking reply", len(waiting), 0)
		ended := h.record(t, "default", origin)
		if ended.State != runner.Stopped || ended.Reply.Halt != runner.HaltAsked || ended.Reply.Failure != stopWhy {
			t.Errorf("run for a reply that a room stop cancelled: expected it stopped for %q, got %s with %+v", stopWhy, ended.State,
				ended.Reply)
		}
		count, _, _ := h.agent.try(origin)
		equal(t, "run count for the stopped reply", count, 1)
		_, reached, replayed, err = h.serving().Halt(ctx, stops.Binding(), "stop:one")
		fine(t, "stopping the room work again under the same id", err)
		if reached != 0 || !replayed {
			t.Errorf("stop repeated under its id: expected a replayed earlier stop and no reached reply, got %d reached and replayed %t",
				reached, replayed)
		}
		h.agent.will("stops", "ann", act{text: "The notes stay unchanged."})
		h.say(t, "stops", "m2", "Never mind, leave them.")
		want = append(want,
			"user: Never mind, leave them.",
			"started ann g1", "ann: The notes stay unchanged.", "settled ann",
			"started bob g1", "passed bob",
			"started cy g1", "passed cy",
			"rest: settled silent_round")
		h.log(t, "stops", "once a message came after the stop", want...)
		h.quiet(t, "stops")
	})
	t.Run("the room shows the approval that a member requests, and the answer reaches the member", func(t *testing.T) {
		h.room(t, "asks")
		h.agent.will("asks", "bob", act{confirm: "wipe", approved: "I wiped the notes.", text: "I left the notes."})
		h.say(t, "asks", "m1", "@bob clear the notes")
		ask := h.asked(t, "asks")
		running := h.reply(t, "asks", "bob")
		seated, err := h.store.Session(ctx, "asks", "bob")
		fine(t, "reading the answer session for bob", err)
		if ask.Member != "bob" || ask.Task != running.Task || ask.Generation != 1 || ask.Session == "" || ask.Session != seated ||
			ask.Request == "" || ask.Choice != "" {
			t.Errorf("approval requested by a member: expected the bob reply to wait for it at try 1 in session %q without an "+
				"answer, got %+v", seated, ask)
		}
		if ask.Command != "/wipe" || ask.Title != "Run /wipe?" || ask.Reason != wipes ||
			!slices.Equal(ask.Choices, []string{approvals.Once, approvals.Deny}) {
			t.Errorf("approval details in the room: expected /wipe titled Run /wipe?, with reason %q and the choices once and deny, "+
				"got %+v", wipes, ask)
		}
		answered, err := h.store.Answer(ctx, "asks", "bob", ask.Task, ask.Generation, ask.Request, approvals.Once)
		fine(t, "answering an approval in the room", err)
		equal(t, "choice recorded for the approval", answered.Choice, approvals.Once)
		h.wake()
		h.log(t, "asks", "once the user answered the approval request from the member",
			"created",
			"user: @bob clear the notes",
			"started bob g1", "bob: I wiped the notes.", "settled bob",
			"rest: settled silent_round")
		h.quiet(t, "asks")
		waiting, err := h.store.Waiting(ctx, "asks")
		fine(t, "reading the approvals in a room after its reply ended", err)
		equal(t, "approvals still waiting after the asking reply ended", len(waiting), 0)
	})
	t.Run("the room stores a file that a reply shares, and a message file reaches the member that the message addresses", func(t *testing.T) {
		h.room(t, "shares")
		report := filepath.Join(h.outside, "report.txt")
		fine(t, "writing the file that a member shares", os.WriteFile(report, []byte("Seven of nine passed.\n"), 0o600))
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
			t.Fatalf("reply that shares a file: expected a reply event that lists one file, got %+v", posted)
		}
		file := posted.Files[0]
		if file.Name != "report.txt" || file.Kind != room.FileOther || file.Mime != "text/plain" || file.Size != 22 {
			t.Errorf("room listing for the file that a reply shares: expected report.txt, a 22-byte text file, got %+v", file)
		}
		for reader, who := range map[string]string{"": "a room reader without a seat", "ann": "another member"} {
			kept, data, err := h.store.Fetch(ctx, "shares", file.ID, reader)
			fine(t, "reading the shared file as "+who, err)
			if kept != file || string(data) != "Seven of nine passed.\n" {
				t.Errorf("file that a reply shared: expected %+v with the content that the member wrote, got %+v with %q", file, kept, data)
			}
		}
		brief, err := h.store.Put(ctx, room.Upload{Room: "shares", ID: "brief-1", Name: "brief.txt", Data: []byte("Ship on Friday.\n")})
		fine(t, "storing a message file", err)
		h.agent.will("shares", "ann", act{text: "It says: ", reads: "brief.txt"})
		h.say(t, "shares", "m2", "@ann what does the brief say?", brief)
		want = append(want,
			"user: @ann what does the brief say? [brief.txt]",
			"started ann g1", "ann: It says: Ship on Friday.", "settled ann",
			"rest: settled silent_round")
		h.log(t, "shares", "once a member read a message file", want...)
		h.quiet(t, "shares")
		runs := h.agent.runs("shares")
		if len(runs) != 2 {
			t.Fatalf("room runs after two messages that each addressed one member: expected 2, got %d", len(runs))
		}
		if handed := strings.Count(runs[1].Text, "[Shared attachment] file: "); handed != 2 {
			t.Errorf("files given to a member on its first room read: expected the file from the reply and the file from the message, "+
				"got %d in %q", handed, runs[1].Text)
		}
		if left := h.handed(t); len(left) > 0 {
			t.Errorf("files given to replies after the replies ended: expected none in the profile folders, got %v", left)
		}
	})
	t.Run("a room stalls after three failed preparations and waits until the user retries it", func(t *testing.T) {
		stalls := h.room(t, "stalls")
		// Another icebath ran the room for a while. It took the message, had ann answer with a file and exited before it wrote the reply
		// event, and the file is no longer bound to that reply
		other := h.takes(t, stalls.Binding(), "another-icebath", room.LeaseTTL)
		draft, err := policy.Say(stalls, "m1", person, "", "@ann share the notes", nil)
		fine(t, "wording a message", err)
		_, _, err = h.store.Append(ctx, draft)
		fine(t, "sending a message to a room that another icebath runs", err)
		stalls = h.found(t, "stalls")
		shot, err := h.store.Snapshot(ctx, "stalls")
		fine(t, "reading the room snapshot for the policy", err)
		rosters, err := h.store.Rosters(ctx, "stalls", shot.Events)
		fine(t, "reading the roster for each event in the snapshot", err)
		decision, err := policy.Plan(stalls, shot, h.limits(), rosters, room.Settings{Routing: room.RoutingEveryone})
		fine(t, "planning the reply that the room owes", err)
		equal(t, "next step for a room with an unanswered message", decision.Kind, policy.Admit)
		owed, err := h.store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
		fine(t, "queueing the reply that the room owes", err)
		try, err := h.store.Start(ctx, owed.Identity, other, owed.Cancels)
		fine(t, "starting the reply as another icebath", err)
		owed.Generation = try.Generation
		_, _, err = h.store.Append(ctx, policy.Started(stalls, owed))
		fine(t, "writing the reply start event", err)
		notes, err := h.store.Put(ctx, room.Upload{Room: "stalls", ID: "notes-1", Name: "notes.txt", Data: []byte("Ship on Friday.\n")})
		fine(t, "storing the file that the reply shares", err)
		held := room.Commit{Room: "stalls", Event: policy.ReplyID(owed), Files: []string{notes.ID}, Shown: true}
		_, err = h.store.Commit(ctx, held)
		fine(t, "binding the file to the reply", err)
		_, err = h.store.Settle(ctx, try, "settle:elsewhere", room.Settled, room.Result{Text: "Here are the notes.",
			Files: []room.File{notes}})
		fine(t, "ending the reply as another icebath", err)
		released, err := h.store.Abort(ctx, "stalls", held.Event, held.Files)
		fine(t, "releasing the file for an unwritten reply", err)
		equal(t, "files released for an unwritten reply", released, 1)
		fine(t, "releasing the room lease as another icebath", h.store.Release(ctx, other))
		h.wake()
		refusal := "The file notes.txt is no longer held for this message. Attach it again, then send the message again."
		want := []string{
			"created",
			"user: @ann share the notes",
			"started ann g1",
			"outage: prepare_failed: Members could not be woken: " + refusal}
		h.log(t, "stalls", "once the room preparation failed three times", want...)
		stall, err := h.store.Stalled(ctx, "stalls")
		fine(t, "reading the room stall state", err)
		if !stall.Stalled || stall.Failures != room.StallAfter || stall.Error != refusal {
			t.Errorf("room after three failed preparations: expected a stall after %d failures for %q, got %+v", room.StallAfter,
				refusal, stall)
		}
		standing, _ := h.standing(t, "stalls")
		equal(t, "stalled flag in the room standing", standing.Stalled, true)
		again := fmt.Sprintf("%s%d", preparation, h.found(t, "stalls").Latest)
		_, err = h.serving().Retry(ctx, stalls.Binding(), again, 0, 0)
		declined(t, "retrying the room preparation while the cause still fails", err, room.ErrFiles)
		_, err = h.serving().Retry(ctx, stalls.Binding(), preparation+"newest", 0, 0)
		declined(t, "retrying a preparation under a name with no event number", err, room.ErrInvalid)
		stall, err = h.store.Stalled(ctx, "stalls")
		fine(t, "reading the room stall state after a failed retry", err)
		equal(t, "stalled flag after another failed retry", stall.Stalled, true)
		h.log(t, "stalls", "after another failed preparation retry", want...)
		_, err = h.store.Commit(ctx, held)
		fine(t, "binding the file to the reply again", err)
		retried, err := h.serving().Retry(ctx, stalls.Binding(), again, 0, 0)
		fine(t, "retrying the room preparation after the file binding came back", err)
		if retried != nil {
			t.Errorf("task returned by a preparation retry: expected nil, got %+v", retried)
		}
		h.wake()
		want = append(want,
			"ann: Here are the notes. [notes.txt]", "settled ann",
			"rest: settled silent_round")
		h.log(t, "stalls", "once the room preparation succeeded again", want...)
		stall, err = h.store.Stalled(ctx, "stalls")
		fine(t, "reading the room stall state after a successful preparation", err)
		if stall.Stalled || stall.Failures != 0 {
			t.Errorf("room after a successful preparation: expected its failure count cleared, got %+v", stall)
		}
		_, err = h.serving().Retry(ctx, stalls.Binding(), again, 0, 0)
		declined(t, "retrying the preparation for a room that is not stalled", err, room.ErrTransition)
		h.quiet(t, "stalls")
	})
	t.Run("a reply that could not start is deferred, then retried on user request or discarded", func(t *testing.T) {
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
		h.log(t, "defers", "once two members could not start", want...)
		h.wait(t, "room defers to have two deferred replies and no lease holder", func() (string, bool) {
			standing, _ := h.standing(t, "defers")
			return fmt.Sprintf("%+v", standing), standing.Counts[room.Deferred] == 2 && !standing.Held
		})
		late := h.reply(t, "defers", "dee")
		equal(t, "status of a reply that could not start", late.Status, room.Deferred)
		fine(t, "making the profile late", os.MkdirAll(h.config.ProfileDir("late"), 0o700))
		h.agent.will("defers", "dee", act{text: "Sorry, I am late."})
		retried, err := h.serving().Retry(ctx, defers.Binding(), late.Task, 0, 0)
		fine(t, "retrying a deferred reply", err)
		h.wake()
		if retried == nil || retried.Status != room.Queued {
			t.Errorf("deferred reply after a retry: expected it queued, got %+v", retried)
		}
		want = append(want, "started dee g2", "dee: Sorry, I am late.", "settled dee")
		h.log(t, "defers", "once a deferred reply was retried", want...)
		for origin, count := range h.agent.origins("defers") {
			equal(t, "run count for try "+origin, count, 1)
		}
		away := h.reply(t, "defers", "gus")
		discarded, err := h.serving().Discard(ctx, defers.Binding(), away.Task, 0, 0)
		fine(t, "discarding a deferred reply", err)
		h.wake()
		if discarded.Status != room.Cancelled || discarded.Cancel != "discard:1" {
			t.Errorf("discarded reply: expected it cancelled under discard:1, got %s under %q", discarded.Status, discarded.Cancel)
		}
		want = append(want, "cancelled gus: stopped")
		h.log(t, "defers", "once a deferred reply was discarded", want...)
		twice, err := h.serving().Discard(ctx, defers.Binding(), away.Task, 0, 0)
		fine(t, "discarding a reply a second time", err)
		equal(t, "status of a reply discarded twice", twice.Status, room.Cancelled)
		_, err = h.serving().Retry(ctx, defers.Binding(), away.Task, 0, 0)
		declined(t, "retrying a discarded reply", err, room.ErrTransition)
		h.quiet(t, "defers")
	})
	t.Run("a stopping icebath requeues its running reply, and the next icebath takes over its rooms", func(t *testing.T) {
		h.room(t, "moves")
		place := park()
		h.agent.will("moves", "ann", act{hold: place}, act{text: "Thought it over."})
		h.say(t, "moves", "m1", "@ann think it over")
		h.reaches(t, place, "the ann reply in room moves to start running")
		h.closes(t, first)
		waiting := h.reply(t, "moves", "ann")
		if waiting.Status != room.Queued || waiting.Generation != 1 {
			t.Errorf("reply that was running when its icebath stopped: expected it queued again after one try, got %s after %d",
				waiting.Status, waiting.Generation)
		}
		_, taken, err := h.store.Lease(ctx, "moves")
		fine(t, "reading the room lease after its icebath stopped", err)
		equal(t, "whether the stopped icebath still has the room lease", taken, false)
		want := []string{
			"created",
			"user: @ann think it over",
			"started ann g1"}
		h.log(t, "moves", "once the icebath that ran its reply stopped", want...)
		// An icebath that exited left a reply running. The lease expires, and no record shows how the reply ended
		lost := h.room(t, "lost")
		draft, err := policy.Say(lost, "m1", person, "", "@bob are you there?", nil)
		fine(t, "wording a message", err)
		_, _, err = h.store.Append(ctx, draft)
		fine(t, "sending a message to a room", err)
		lost = h.found(t, "lost")
		shot, err := h.store.Snapshot(ctx, "lost")
		fine(t, "reading the room snapshot for the policy", err)
		rosters, err := h.store.Rosters(ctx, "lost", shot.Events)
		fine(t, "reading the roster for each event in the snapshot", err)
		decision, err := policy.Plan(lost, shot, h.limits(), rosters, room.Settings{Routing: room.RoutingEveryone})
		fine(t, "planning the reply that the room owes", err)
		equal(t, "next step for a room with an unanswered message", decision.Kind, policy.Admit)
		owed, err := h.store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
		fine(t, "queueing the reply that the room owes", err)
		dead := h.takes(t, lost.Binding(), "an-icebath-that-died", 300*time.Millisecond)
		try, err := h.store.Start(ctx, owed.Identity, dead, owed.Cancels)
		fine(t, "starting the reply as an icebath about to die", err)
		owed.Generation = try.Generation
		_, _, err = h.store.Append(ctx, policy.Started(lost, owed))
		fine(t, "writing the reply start event", err)
		second := h.another()
		want = append(want,
			"started ann g2", "ann: Thought it over.", "settled ann",
			"rest: settled silent_round")
		h.log(t, "moves", "once another icebath took over the room", want...)
		before, _, session := h.agent.try(room.Origin(waiting.Identity, 1))
		after, _, resumed := h.agent.try(room.Origin(waiting.Identity, 2))
		if before != 1 || after != 1 || session == "" || resumed != session {
			t.Errorf("reply restarted by the icebath that took over its room: expected one run for each try, with the second try in "+
				"session %q from the first try, got %d and %d runs, with the second try in %q", session, before, after, resumed)
		}
		h.log(t, "lost", "once no record turned up for the reply that a dead icebath left running",
			"created",
			"user: @bob are you there?",
			"started bob g1", "deferred bob g1: "+unknownWhy,
			"rest: settled silent_round")
		unknown := h.reply(t, "lost", "bob")
		equal(t, "status of a reply that a dead icebath left running", unknown.Status, room.Deferred)
		count, _, _ := h.agent.try(room.Origin(unknown.Identity, 1))
		equal(t, "runs in this icebath for the try that a dead icebath started", count, 0)
		h.agent.will("lost", "bob", act{text: "I am here."})
		retried, err := second.Retry(ctx, lost.Binding(), unknown.Task, 0, 0)
		fine(t, "retrying a reply that a dead icebath left running", err)
		h.wake()
		if retried == nil || retried.Status != room.Queued {
			t.Errorf("reply without a run record after a retry: expected it queued, got %+v", retried)
		}
		h.log(t, "lost", "once the reply was retried",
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
			h.log(t, id, "once two icebaths checked the room",
				"created",
				"user: Count off.",
				"started ann g1", "ann: Said by ann.", "settled ann",
				"started bob g1", "bob: Said by bob.", "settled bob",
				"started cy g1", "cy: Said by cy.", "settled cy",
				"rest: settled silent_round")
			calls := h.agent.origins(id)
			equal(t, "tries run for the replies in room "+id, len(calls), 3)
			for origin, count := range calls {
				equal(t, "run count for try "+origin, count, 1)
			}
			tasks, err := h.store.Tasks(ctx, id)
			fine(t, "reading the replies in room "+id, err)
			for _, task := range tasks {
				if task.Status != room.Settled || task.Generation != 1 {
					t.Errorf("the reply from %s in room %s: expected it settled at its first try, got %s after %d", task.Work.Member, id,
						task.Status, task.Generation)
				}
			}
			h.quiet(t, id)
		}
		h.closes(t, third)
	})
	t.Run("moving a profile folder stops and requeues the profile reply and delays new replies for that profile", func(t *testing.T) {
		h.room(t, "relocates")
		place := park()
		h.agent.will("relocates", "cy", act{hold: place}, act{text: "It came."})
		h.say(t, "relocates", "m1", "@cy wait for it")
		h.reaches(t, place, "the cy reply in room relocates to start running")
		running := h.reply(t, "relocates", "cy")
		asked := time.Now()
		fine(t, "stopping the replies for profile home", h.serving().Stop("home"))
		h.log(t, "relocates", "once the reply for the moved profile restarted",
			"created",
			"user: @cy wait for it",
			"started cy g1",
			"started cy g2", "cy: It came.", "settled cy",
			"rest: settled silent_round")
		before, _, _ := h.agent.try(room.Origin(running.Identity, 1))
		after, began, _ := h.agent.try(room.Origin(running.Identity, 2))
		if before != 1 || after != 1 {
			t.Errorf("tries for a reply after its profile moved: expected one run for each try, got %d and %d", before, after)
		}
		if waited := began.Sub(asked); waited < heldFor {
			t.Errorf("delay before a new reply for the moved profile: expected at least %s, got %s", heldFor, waited)
		}
		h.quiet(t, "relocates")
	})
	t.Run("nothing remains once every room is idle", func(t *testing.T) {
		h.wait(t, "every room to become idle", func() (string, bool) {
			standings, err := h.store.Standings(ctx)
			return fmt.Sprintf("%+v and the error %v", standings, err), err == nil && len(standings) == 0
		})
		if left := h.handed(t); len(left) > 0 {
			t.Errorf("files given to replies: expected none in the profile folders, got %v", left)
		}
		if unsaid := h.agent.unsaid(); len(unsaid) > 0 {
			t.Errorf("queued member acts: expected every act done, got acts left for %v", unsaid)
		}
	})
}

// A room with no owner is not worked on: the user's message to it is prepared, so its first reply is queued, and that reply never
// starts, while the room with an owner that got the same message after it is worked on from the message to the end of its discussion.
// Every look that worked the room with an owner had the room with no owner due as well
func TestARoomWithNoOwnerIsNotWorkedOn(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	h.hosted()
	seated, err := policy.Seat(trio(), nil)
	fine(t, "seating the members for the room with no owner", err)
	_, fresh, err := h.store.Create(ctx, room.Spec{ID: "astray", Name: "Room astray", Members: seated})
	fine(t, "making the room with no owner", err)
	if !fresh {
		t.Fatal("making the room with no owner: expected a new room, got an existing room")
	}
	h.say(t, "astray", "m1", "Is anyone here?")
	h.room(t, "owned")
	h.agent.will("owned", "ann", act{text: "Here."})
	h.say(t, "owned", "m1", "Is anyone here?")
	h.log(t, "owned", "once every member of the room with an owner answered",
		"created",
		"user: Is anyone here?",
		"started ann g1", "ann: Here.", "settled ann",
		"started bob g1", "passed bob",
		"started cy g1", "passed cy",
		"rest: settled silent_round")
	h.quiet(t, "owned")
	equal(t, "runs in the room with no owner", len(h.agent.runs("astray")), 0)
	tasks, err := h.store.Tasks(ctx, "astray")
	fine(t, "reading the replies in the room with no owner", err)
	if len(tasks) != 1 || tasks[0].Work.Member != "ann" || tasks[0].Status != room.Queued || tasks[0].Generation != 0 {
		t.Fatalf("replies in the room with no owner: expected the reply from ann queued and never started, got %+v", tasks)
	}
	standing, busy := h.standing(t, "astray")
	if !busy || standing.Counts[room.Queued] != 1 {
		t.Errorf("work state of the room with no owner: expected one queued reply, got %+v", standing)
	}
	h.log(t, "astray", "with its reply never started", "created", "user: Is anyone here?")
}
