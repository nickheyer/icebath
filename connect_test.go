package icebath

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// heard keeps the events a client tells the test, in order.
type heard struct {
	mu     sync.Mutex
	events []Event
	// told is closed and replaced whenever an event arrives
	told chan struct{}
}

func newHeard() *heard {
	return &heard{told: make(chan struct{})}
}

// hear is the client's Events receiver.
func (h *heard) hear(event Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
	close(h.told)
	h.told = make(chan struct{})
}

// await returns the n-th event of kind the client told, counting from one, and fails the test when it does not come within bound.
func (h *heard) await(t *testing.T, kind EventKind, n int) Event {
	t.Helper()
	defer step(t, fmt.Sprintf("wait for event %d of kind %s", n, kind))()
	timeout := time.NewTimer(bound)
	defer timeout.Stop()
	for {
		h.mu.Lock()
		seen := 0
		for _, event := range h.events {
			if event.Kind == kind {
				if seen++; seen == n {
					h.mu.Unlock()
					return event
				}
			}
		}
		told := h.told
		h.mu.Unlock()
		select {
		case <-told:
		case <-timeout.C:
			t.Fatalf("event %d of kind %s never came, the client told %v", n, kind, h.kinds())
		}
	}
}

// first returns the first event of any of kinds the program heard, and fails the test when none comes within bound.
func (h *heard) first(t *testing.T, kinds ...EventKind) Event {
	t.Helper()
	defer step(t, fmt.Sprintf("wait for the first event of the kinds %v", kinds))()
	timeout := time.NewTimer(bound)
	defer timeout.Stop()
	for {
		h.mu.Lock()
		for _, event := range h.events {
			if slices.Contains(kinds, event.Kind) {
				h.mu.Unlock()
				return event
			}
		}
		told := h.told
		h.mu.Unlock()
		select {
		case <-told:
		case <-timeout.C:
			t.Fatalf("no event of the kinds %v came, the program heard %v", kinds, h.kinds())
		}
	}
}

// count returns how many events of kind the client told so far.
func (h *heard) count(kind EventKind) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, event := range h.events {
		if event.Kind == kind {
			n++
		}
	}
	return n
}

// kinds returns the kinds of every event told so far.
func (h *heard) kinds() []EventKind {
	h.mu.Lock()
	defer h.mu.Unlock()
	var kinds []EventKind
	for _, event := range h.events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// stops returns the server options of the embedded server a client made with Connect starts, which tell stopped once that server
// stopped, with the event that says how. It never holds the server's events up.
func stops() (ServerOptions, <-chan Event) {
	stopped := make(chan Event, 1)
	return ServerOptions{Events: func(event Event) {
		if event.Kind != EventStopped {
			return
		}
		select {
		case stopped <- event:
		default:
		}
	}}, stopped
}

// awaitStop waits for the embedded server a client made with Connect started to tell it stopped, and fails the test when it does not
// within the test's bound or stopped for another reason than the client leaving it.
func awaitStop(t *testing.T, stopped <-chan Event) {
	t.Helper()
	select {
	case event := <-stopped:
		if event.Err != nil {
			t.Errorf("the embedded server the client left stopped with %v, want a stop the client asked for", event.Err)
		}
	case <-timed(t).Done():
		t.Fatal("the embedded server the client left never stopped")
	}
}

// folderWith returns a settings folder with the profiles names, ready for a saved server.
func folderWith(t *testing.T, dir string, names ...string) string {
	t.Helper()
	for _, name := range append([]string{profile.Default}, names...) {
		if err := os.MkdirAll(filepath.Join(dir, "profiles", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// connected returns a client made with Connect for opts, closed when the test ends.
func connected(t *testing.T, opts ConnectOptions) *Client {
	t.Helper()
	joined := step(t, "Connect")
	c, err := Connect(timed(t), opts)
	joined()
	if err != nil {
		t.Fatalf("Connect(%+v) failed: %v", opts, err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// pinged reports whether a ping through c answers.
func pinged(t *testing.T, c *Client) error {
	t.Helper()
	_, err := serverv1connect.NewServerServiceClient(c.Conn()).Ping(timed(t), &serverv1.PingRequest{})
	return err
}

// TestConnectUsesTheSavedServerWhileItAnswers verifies that a profile whose saved server answers works there: the client reaches it
// with the password, says hello there, keeps the profile it has there, and tells one EventJoined.
func TestConnectUsesTheSavedServerWhileItAnswers(t *testing.T) {
	dir := folderWith(t, isolated(t))
	far := remoteServer(t, "secret-password-1", profile.Default, "work")
	if err := Save(dir, profile.Default, far.link(t)); err != nil {
		t.Fatal(err)
	}
	events := newHeard()
	c := connected(t, ConnectOptions{Dir: dir, Client: ClientOptions{Answers: true, Label: Label{Name: "notes"}, Events: events.hear}})
	joined := events.await(t, EventJoined, 1)
	if want := Redacted(far.link(t)); joined.Reach.Server != want || joined.Reach.Local || joined.Reach.Fell != "" ||
		joined.Reach.Profile != profile.Default {
		t.Errorf("EventJoined reaches %+v, want the saved server %s for profile default", joined.Reach, want)
	}
	if strings.Contains(joined.Reach.Server, far.password) || strings.Contains(joined.Text, far.password) {
		t.Error("the join tells the server's password")
	}
	if label, ok := far.srv.Windows.Label(c.Window()); !ok || label.Name != "notes" {
		t.Errorf("the saved server knows the window as %+v (%t), want the label notes", label, ok)
	}
	if err := pinged(t, c); err != nil {
		t.Fatalf("a ping to the saved server failed: %v", err)
	}
	if c.NeedsReconnect("work") {
		t.Error("a client on a saved server needs a reconnect to switch profiles there")
	}
	if env := c.ShellEnv(""); !slices.Contains(env, config.ServerProfileVariable+"="+profile.Default) ||
		!slices.Contains(env, config.HomeVariable+"="+dir) {
		t.Errorf("ShellEnv() = %v, want the folder and the profile used on the saved server", env)
	}
	if n := events.count(EventJoined); n != 1 {
		t.Errorf("the first connect told %d EventJoined, want 1", n)
	}
}

// TestAClientStartedFromAShellWorksInTheProfileItsParentUsedThere verifies that a client that ICEBATH_PROFILE picked the local profile
// for takes ICEBATH_SERVER_PROFILE as its profile on the saved server.
func TestAClientStartedFromAShellWorksInTheProfileItsParentUsedThere(t *testing.T) {
	dir := folderWith(t, isolated(t))
	far := remoteServer(t, "secret-password-2", profile.Default, "work")
	if err := Save(dir, profile.Default, far.link(t)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ProfileVariable, profile.Default)
	t.Setenv(config.ServerProfileVariable, "work")
	c := connected(t, ConnectOptions{Dir: dir})
	if c.Profile() != "work" || c.Reach().Profile != "work" {
		t.Errorf("the client works in %q (reach %q) on the saved server, want work", c.Profile(), c.Reach().Profile)
	}
}

// TestConnectFallsBackRechecksAndMovesBack verifies the whole fallback: a saved server that does not answer leaves the client on an
// embedded server with the reason, the client asks again and tells EventAnswers once the server answers, and Move takes it back there,
// ending the streams open on the embedded server with ErrMoved, saying hello on the saved server and stopping the embedded server.
func TestConnectFallsBackRechecksAndMovesBack(t *testing.T) {
	dir := folderWith(t, isolated(t))
	far := remoteServer(t, "secret-password-3", profile.Default)
	link := far.link(t)
	if err := Save(dir, profile.Default, link); err != nil {
		t.Fatal(err)
	}
	far.answer(false)
	events := newHeard()
	embedded, stopped := stops()
	c := connected(t, ConnectOptions{Dir: dir, Recheck: 100 * time.Millisecond, Server: embedded, Client: ClientOptions{Answers: true,
		ConnectWait: 5 * time.Second, Events: events.hear}})
	fell := events.await(t, EventFell, 1)
	if fell.Reach.Fell != Redacted(link) || fell.Reach.Why == "" || fell.Reach.Answers || fell.Reach.Server != "" {
		t.Fatalf("EventFell reaches %+v, want the embedded server, falling back from %s with a reason", fell.Reach, Redacted(link))
	}
	if !c.NeedsReconnect(profile.Default) {
		t.Error("a client on a fallback does not need a reconnect to reach the server it should use")
	}
	if seen := Observe(timed(t), dir); seen.State != StateHosted || seen.Server.PID != os.Getpid() {
		t.Errorf("the folder is %s by %d, want hosted by the embedded server of this process", seen.State, seen.Server.PID)
	}
	if err := pinged(t, c); err != nil {
		t.Fatalf("a ping to the embedded server failed: %v", err)
	}
	ctx := timed(t)
	stream, err := serverv1connect.NewServerServiceClient(c.Conn()).Hosting(ctx, &serverv1.HostingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Receive(); err != nil {
		t.Fatalf("the embedded server's Hosting stream failed: %v", err)
	}
	far.answer(true)
	answers := events.await(t, EventAnswers, 1)
	if !answers.Reach.Answers || !c.Reach().Answers {
		t.Errorf("EventAnswers reaches %+v, want the saved server answering", answers.Reach)
	}
	if err := c.Move(ctx, nil); err != nil {
		t.Fatalf("Move() failed: %v", err)
	}
	joined := events.await(t, EventJoined, 2)
	if joined.Reach.Server != Redacted(link) || joined.Reach.Fell != "" {
		t.Errorf("after Move the client reaches %+v, want the saved server", joined.Reach)
	}
	for {
		if _, err = stream.Receive(); err != nil {
			break
		}
	}
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, ErrMoved) {
		t.Errorf("the stream on the embedded server ended with %v, want Unavailable with ErrMoved", err)
	}
	if _, ok := far.srv.Windows.Label(c.Window()); !ok {
		t.Error("the client said no hello on the saved server it moved to")
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the move failed: %v", err)
	}
	awaitStop(t, stopped)
	if seen := Observe(ctx, dir); seen.State != StateAbsent {
		t.Errorf("after the embedded server stopped the folder is %s, want absent", seen.State)
	}
	if n := events.count(EventJoined); n != 2 {
		t.Errorf("one move told %d EventJoined in all, want 2", n)
	}
}

// TestConnectAttachesToTheFoldersServer verifies that a profile with no saved server attaches to the server of its settings folder on
// this computer, a standalone server or a program that hosts the folder, through its control channel, and starts no server of its own.
func TestConnectAttachesToTheFoldersServer(t *testing.T) {
	for _, kind := range []string{"dedicated", "embedded"} {
		t.Run(kind, func(t *testing.T) {
			dir := isolated(t)
			holder := startHelper(t, kind, dir)
			address := strings.TrimPrefix(holder.await(t, "helper ready "), "helper ready ")
			c := connected(t, ConnectOptions{Dir: dir})
			reach := c.Reach()
			if !reach.Local || !strings.HasSuffix(reach.Server, address[strings.LastIndex(address, ":"):]) {
				t.Errorf("the client reaches %+v, want the folder's server at %s attached through the control channel", reach, address)
			}
			if err := pinged(t, c); err != nil {
				t.Fatalf("a ping to the folder's server failed: %v", err)
			}
			if seen := Observe(timed(t), dir); seen.Server.PID != holder.pid() {
				t.Errorf("the folder is held by %d, want the helper %d", seen.Server.PID, holder.pid())
			}
			c.Close()
			holder.stop(t)
		})
	}
}

// TestConnectRunsTheChatAppsBesideAServerThatServesSessionsOnly verifies that a client made with Connect that attaches to the folder's
// server, which serves sessions only and leaves the chat apps and scheduled jobs to its clients, runs them in a server of its own
// process, and that this server stops and gives way to an embedded server that publishes the folder once the folder's server stops.
func TestConnectRunsTheChatAppsBesideAServerThatServesSessionsOnly(t *testing.T) {
	dir := isolated(t)
	setup := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	if _, err := configv1connect.NewConfigServiceClient(clientOf(t, setup).Conn()).Set(ctx, &configv1.SetRequest{
		Key: gatewayconfig.SessionsOnly, Value: "true"}); err != nil {
		t.Fatal(err)
	}
	if err := setup.Stop(); err != nil {
		t.Fatal(err)
	}
	holder := startHelper(t, "dedicated", dir)
	holder.await(t, "helper ready")
	served, events := newHeard(), newHeard()
	c := connected(t, ConnectOptions{Dir: dir, Server: ServerOptions{Events: served.hear}, Client: ClientOptions{Events: events.hear}})
	if reach := c.Reach(); !reach.Local {
		t.Fatalf("the client reaches %+v, want the folder's server that serves sessions only", reach)
	}
	if _, err := Start(ctx, ServerOptions{Dir: t.TempDir(), Private: true}); !errors.Is(err, ErrRunning) {
		t.Errorf("Start() beside the client that runs the chat apps = %v, want ErrRunning", err)
	}
	holder.stop(t)
	events.await(t, EventHostLeft, 1)
	if stopped := served.await(t, EventStopped, 1); stopped.Err != nil {
		t.Errorf("the server that ran the chat apps stopped with %v, want a stop the client asked for", stopped.Err)
	}
	if joined := events.await(t, EventJoined, 2); joined.Reach.Local || joined.Reach.Server != "" {
		t.Errorf("after the folder's server stopped the client reaches %+v, want an embedded server of its own", joined.Reach)
	}
	served.first(t, EventPublished, EventClaimed)
	if seen := Observe(ctx, dir); seen.State != StateHosted || seen.Server.PID != os.Getpid() {
		t.Errorf("the folder is %s by %d, want hosted by this process", seen.State, seen.Server.PID)
	}
}

// TestConnectJoinsTheNextHostWhenItsHostLeaves verifies that a client attached to a program that hosts the folder tells EventHostLeft
// when that program stops, serves the folder with an embedded server of its own, tells EventJoined, and keeps answering calls through
// the same connection.
func TestConnectJoinsTheNextHostWhenItsHostLeaves(t *testing.T) {
	dir := isolated(t)
	holder := startHelper(t, "embedded", dir)
	holder.await(t, "helper ready")
	served, events := newHeard(), newHeard()
	c := connected(t, ConnectOptions{Dir: dir, Server: ServerOptions{Events: served.hear}, Client: ClientOptions{Events: events.hear}})
	if !c.Reach().Local {
		t.Fatalf("the client reaches %+v, want the helper that hosts the folder", c.Reach())
	}
	conn := c.Conn()
	holder.stop(t)
	left := events.await(t, EventHostLeft, 1)
	if !left.Embedded {
		t.Errorf("EventHostLeft = %+v, want the host marked as a program with an embedded server", left)
	}
	joined := events.await(t, EventJoined, 2)
	if joined.Reach.Local || joined.Reach.Server != "" {
		t.Errorf("after the host left the client reaches %+v, want its own embedded server", joined.Reach)
	}
	if c.Conn() != conn {
		t.Error("the connection changed with the move")
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the host left failed: %v", err)
	}
	// The embedded server publishes the folder at once, or once the host that left finished closing.
	served.first(t, EventPublished, EventClaimed)
	if seen := Observe(timed(t), dir); seen.State != StateHosted || seen.Server.PID != os.Getpid() {
		t.Errorf("the folder is %s by %d, want hosted by this process", seen.State, seen.Server.PID)
	}
}

// TestConnectFollowsTheSavedServerOfItsProfile verifies that saving a server for the profile a client uses moves the client there, and
// removing it moves the client back to this computer's server.
func TestConnectFollowsTheSavedServerOfItsProfile(t *testing.T) {
	dir := folderWith(t, isolated(t))
	far := remoteServer(t, "secret-password-4", profile.Default)
	events := newHeard()
	c := connected(t, ConnectOptions{Dir: dir, Client: ClientOptions{Events: events.hear}})
	if reach := c.Reach(); reach.Server != "" || reach.Local {
		t.Fatalf("a folder with nothing serving it reaches %+v, want an embedded server", reach)
	}
	if err := Save(dir, profile.Default, far.link(t)); err != nil {
		t.Fatal(err)
	}
	if moved := events.await(t, EventJoined, 2); moved.Reach.Server != Redacted(far.link(t)) {
		t.Errorf("after the profile saved a server the client reaches %+v, want that server", moved.Reach)
	}
	if err := Save(dir, profile.Default, ""); err != nil {
		t.Fatal(err)
	}
	if back := events.await(t, EventJoined, 3); back.Reach.Server != "" || back.Reach.Fell != "" {
		t.Errorf("after the saved server was removed the client reaches %+v, want this computer's server", back.Reach)
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the moves failed: %v", err)
	}
}

// TestSwitchMovesToTheServerOfAnotherProfile verifies that switching a client made with Connect to a profile that saved a server moves
// the client there with the first call: NeedsReconnect says so beforehand from the folder alone, SwitchBlock finds no work on the idle
// embedded server, Switch returns once the client works in that profile on the saved server, and the embedded server the client left
// stops. The package's servers download nothing while they start (TestMain), so no startup work holds a profile folder, and a switch
// that work held would fail with BlockedError instead of staying put in silence.
func TestSwitchMovesToTheServerOfAnotherProfile(t *testing.T) {
	dir := folderWith(t, isolated(t), "work")
	far := remoteServer(t, "secret-password-5", "work")
	if err := Save(dir, "work", far.link(t)); err != nil {
		t.Fatal(err)
	}
	embedded, stopped := stops()
	events := newHeard()
	c := connected(t, ConnectOptions{Dir: dir, Server: embedded, Client: ClientOptions{Events: events.hear}})
	if !c.NeedsReconnect("work") || c.NeedsReconnect(profile.Default) {
		t.Errorf("NeedsReconnect says %t for work and %t for default, want true and false", c.NeedsReconnect("work"),
			c.NeedsReconnect(profile.Default))
	}
	ctx := timed(t)
	if block, err := c.SwitchBlock(ctx, "work", ""); block != nil || err != nil {
		t.Fatalf("SwitchBlock() on an idle server = (%+v, %v), want nothing", block, err)
	}
	if err := c.Switch(ctx, "work"); err != nil {
		t.Fatalf("Switch(work) failed: %v", err)
	}
	if reach := c.Reach(); reach.Server != Redacted(far.link(t)) || reach.Profile != "work" || reach.Fell != "" || c.Profile() != "work" {
		t.Errorf("after the switch the client reaches %+v in profile %q, want the saved server of work", reach, c.Profile())
	}
	if joined := events.await(t, EventJoined, 2); joined.Reach.Server != Redacted(far.link(t)) {
		t.Errorf("the switch told EventJoined for %+v, want the saved server of work", joined.Reach)
	}
	if _, ok := far.srv.Windows.Label(c.Window()); !ok {
		t.Error("the client said no hello on the saved server it switched to")
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the switch failed: %v", err)
	}
	awaitStop(t, stopped)
}

// TestASwitchThatCannotHappenChangesNothing verifies that Switch of a client made with Connect fails for a profile the settings folder
// does not have, and leaves the client on its server and profile.
func TestASwitchThatCannotHappenChangesNothing(t *testing.T) {
	dir := folderWith(t, isolated(t))
	c := connected(t, ConnectOptions{Dir: dir})
	ctx := timed(t)
	before := c.Reach()
	if err := c.Switch(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("Switch() to a profile the folder lacks = %v, want a sentence that names it", err)
	}
	if after := c.Reach(); after != before || c.Profile() != before.Profile {
		t.Errorf("a refused switch moved the client from %+v to %+v in profile %q", before, after, c.Profile())
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after a refused switch failed: %v", err)
	}
}

// TestASavedServerThatCannotBeReadRefusesTheConnect verifies that a profile whose saved server file cannot be read fails the connect
// with a sentence that says where the file is, rather than picking another server.
func TestASavedServerThatCannotBeReadRefusesTheConnect(t *testing.T) {
	dir := folderWith(t, isolated(t))
	if err := os.WriteFile(filepath.Join(dir, "profiles", profile.Default, "server.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Saved(dir, profile.Default); err == nil {
		t.Fatal("Saved() read a broken file")
	}
	_, err := Connect(timed(t), ConnectOptions{Dir: dir})
	if err == nil || !strings.Contains(err.Error(), "server.json") {
		t.Errorf("Connect() with a broken saved server = %v, want a sentence that names the file", err)
	}
}

// TestSwitchBlockSummary verifies the sentence a block of running work says, and that a nil or empty block says nothing.
func TestSwitchBlockSummary(t *testing.T) {
	var none *SwitchBlock
	if got := none.Summary("switch"); got != "" {
		t.Errorf("nil SwitchBlock.Summary = %q, want empty", got)
	}
	if got := (&SwitchBlock{}).Summary("switch"); got != "" {
		t.Errorf("empty SwitchBlock.Summary = %q, want empty", got)
	}
	got := (&SwitchBlock{WorkingSessions: 1, WaitingSessions: 2, RunningSubagents: 1}).Summary("move")
	if want := "1 session is working, 2 sessions are waiting for you and 1 subagent is running on the local server. Stop them or wait " +
		"for completion, then move."; got != want {
		t.Errorf("Summary() = %q, want %q", got, want)
	}
	if got := (&SwitchBlock{ProfileBusy: "default"}).Summary(""); got != "The local server is busy. Wait for it to finish, then continue." {
		t.Errorf("ProfileBusy Summary() = %q", got)
	}
}

// TestAClientWithAFixedServerRefusesAMove verifies that Move refuses for a client that reaches one server for its life, that Switch
// takes a profile that server has, and that Switch refuses a profile it lacks and leaves the window on the profile it had.
func TestAClientWithAFixedServerRefusesAMove(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c, err := srv.Client(ctx, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Move(ctx, nil); !errors.Is(err, errFixed) {
		t.Errorf("Move() of a client of a Server = %v, want the refusal", err)
	}
	if err := c.Switch(ctx, profile.Default); err != nil || c.Profile() != profile.Default || c.Reach().Profile != profile.Default {
		t.Errorf("Switch() to the server's own profile = %v, in profile %q, want nil in default", err, c.Profile())
	}
	if err := c.Switch(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("Switch() to a profile the server lacks = %v, want a sentence that names it", err)
	}
	if c.Profile() != profile.Default || c.Reach().Profile != profile.Default {
		t.Errorf("a refused switch left the window in %q (reach %q), want default", c.Profile(), c.Reach().Profile)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.Switch(canceled, profile.Default); !errors.Is(err, context.Canceled) {
		t.Errorf("Switch() with an ended context = %v, want the end of the context and no switch", err)
	}
}
