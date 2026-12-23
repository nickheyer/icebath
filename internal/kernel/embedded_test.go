package kernel

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/client"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	languagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/languages/v1/languagesv1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

const (
	// helperKind names what the test binary serves when a test runs it as a second process, and helperDir the settings folder.
	helperKind = "ICEBATH_KERNEL_TEST_HELPER"
	helperDir  = "ICEBATH_KERNEL_TEST_DIR"
	// helperWait bounds how long a test waits for a helper process to say something or to end.
	helperWait = 2 * time.Minute
)

// embedded starts an embedded server for the test and stops it when the test ends.
func embedded(t *testing.T, opts Embedding) *Embedded {
	t.Helper()
	e, err := embed(t.Context(), t, opts)
	if err != nil {
		t.Fatalf("Embed(%+v) failed: %v", opts, err)
	}
	t.Cleanup(func() { within(t, "Stop()", func() { _ = e.Stop() }) })
	return e
}

// within runs f and fails the test, naming what hung and with the stack of every goroutine, when f has not returned within helperWait, so
// a start or a stop that hangs fails in minutes and says where, instead of holding the package until its timeout. It reports whether f
// returned. f must not stop the test.
func within(t *testing.T, what string, f func()) bool {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	timer := time.NewTimer(helperWait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		var stacks strings.Builder
		pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Errorf("%s did not return within %s:\n%s", what, helperWait, stacks.String())
		return false
	}
}

// embed runs Embed within helperWait. A server whose Embed returns only after the test gave up on it is still stopped before the test
// ends, when Embed returns within another helperWait.
func embed(ctx context.Context, t *testing.T, opts Embedding) (*Embedded, error) {
	t.Helper()
	var e *Embedded
	var err error
	returned := make(chan struct{})
	if !within(t, "Embed", func() {
		defer close(returned)
		e, err = Embed(ctx, opts)
	}) {
		t.Cleanup(func() {
			select {
			case <-returned:
				if e != nil {
					within(t, "Stop()", func() { _ = e.Stop() })
				}
			case <-time.After(helperWait):
			}
		})
		t.FailNow()
	}
	return e, err
}

// halted stops e within helperWait and returns what Stop returned.
func halted(t *testing.T, e *Embedded) error {
	t.Helper()
	var err error
	if !within(t, "Stop()", func() { err = e.Stop() }) {
		t.FailNow()
	}
	return err
}

// observed observes dir giving its control channel helperWait to answer, instead of the two seconds a look with no deadline gets, so a
// server that answers slowly on a busy computer is still seen as it is.
func observed(t *testing.T, dir string) client.Observation {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), helperWait)
	defer stop()
	return client.Observe(ctx, dir)
}

// TestAnEmbeddedServerLeavesTheProgramAsItWas verifies that starting and stopping an embedded server changes none of the process-wide
// state of the program that runs it, and writes nothing to its standard error.
func TestAnEmbeddedServerLeavesTheProgramAsItWas(t *testing.T) {
	dir := isolateKernelEnv(t)
	// The logger shows nothing on a console before any server starts in a program, as earlier tests of this package may have left it.
	logx.Show(zerolog.Disabled)
	before := keptNow(t)
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = write
	// Standard error is the process's own again however the test ends, so no later test writes into the pipe.
	restore := sync.OnceFunc(func() {
		os.Stderr = stderr
		write.Close()
	})
	t.Cleanup(restore)
	written := make(chan []byte, 1)
	go func() {
		all, _ := io.ReadAll(read)
		written <- all
	}()
	e, err := embed(t.Context(), t, Embedding{Dir: dir})
	if err == nil {
		// The server stops however the test ends. Stop takes any number of calls, so the stop below stays the one the test checks.
		t.Cleanup(func() { within(t, "Stop()", func() { _ = e.Stop() }) })
		// The program's own client reaches the server in process.
		_, err = serverv1connect.NewServerServiceClient(client.InProcess(e.Services, nil)).Busy(t.Context(), &serverv1.BusyRequest{})
		err = errors.Join(err, halted(t, e))
	}
	restore()
	var got []byte
	select {
	case got = <-written:
	case <-time.After(helperWait):
		t.Fatalf("standard error stayed open %s after the embedded server stopped", helperWait)
	}
	read.Close()
	if err != nil {
		t.Fatalf("the embedded server failed: %v", err)
	}
	if len(got) > 0 {
		t.Errorf("the embedded server wrote to standard error: %q", got)
	}
	if after := keptNow(t); after != before {
		t.Errorf("the embedded server changed the process:\nbefore %+v\nafter  %+v", before, after)
	}
}

// kept is the process-wide state a program keeps that an embedded server must leave as it found it.
type kept struct {
	environ, folder         string
	transport, dial, http2  string
	resolver, resolverDial  string
	preferGo                bool
	logger, ignored, system string
}

// keptNow reads the process-wide state of this process.
func keptNow(t *testing.T) kept {
	t.Helper()
	environ := os.Environ()
	slices.Sort(environ)
	folder, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	k := kept{environ: strings.Join(environ, "\n"), folder: folder, transport: fmt.Sprintf("%p", http.DefaultTransport),
		resolver: fmt.Sprintf("%p", net.DefaultResolver), resolverDial: funcAt(net.DefaultResolver.Dial),
		preferGo: net.DefaultResolver.PreferGo, logger: fmt.Sprintf("%p", slog.Default()), system: systemKept(t)}
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		k.dial, k.http2 = funcAt(transport.DialContext), fmt.Sprintf("%p", transport.HTTP2)
	}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		k.ignored += fmt.Sprintf("%v=%t ", sig, signal.Ignored(sig))
	}
	return k
}

// funcAt names the code a function value runs, or nil.
func funcAt(f any) string {
	v := reflect.ValueOf(f)
	if !v.IsValid() || v.IsNil() {
		return "nil"
	}
	return strconv.FormatUint(uint64(v.Pointer()), 16)
}

// TestOneServerRunsInAProcess verifies that a second embedded start and the standalone start both refuse while a server runs, and that
// the next start succeeds once that server stopped.
func TestOneServerRunsInAProcess(t *testing.T) {
	dir := isolateKernelEnv(t)
	// refused fails the test unless err is want, stopping a server that started when it should not have, so no server outlives the test.
	refused := func(what string, e *Embedded, err, want error) {
		t.Helper()
		if e != nil {
			halted(t, e)
		}
		if !errors.Is(err, want) {
			t.Errorf("%s = %v, want %v", what, err, want)
		}
	}
	e, err := embed(t.Context(), t, Embedding{Dir: dir, Private: true, Dedicated: true})
	refused("Embed(Private and Dedicated)", e, err, errChoice)
	first, err := embed(t.Context(), t, Embedding{Dir: dir, Private: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { within(t, "Stop()", func() { _ = first.Stop() }) })
	e, err = embed(t.Context(), t, Embedding{Dir: t.TempDir(), Private: true})
	refused("a second Embed", e, err, ErrRunning)
	// The guard comes before anything else the standalone start does, so a context that already ended still meets it, and a start the
	// guard let through ends at once instead of serving until the test ends.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ended); !errors.Is(err, ErrRunning) {
		t.Errorf("the standalone start beside an embedded server = %v, want ErrRunning", err)
	}
	if err := halted(t, first); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	second, err := embed(t.Context(), t, Embedding{Dir: dir, Private: true})
	if err != nil {
		t.Fatalf("Embed after Stop failed: %v", err)
	}
	if err := halted(t, second); err != nil {
		t.Fatalf("Stop() of the second server = %v", err)
	}
}

// TestAPrivateServerOpensNoChannelAndNoPort verifies that a private server publishes nothing, while the program's own clients reach it
// in process and every method of the server answers.
func TestAPrivateServerOpensNoChannelAndNoPort(t *testing.T) {
	dir := isolateKernelEnv(t)
	e := embedded(t, Embedding{Dir: dir, Private: true})
	ctx := t.Context()
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); !errors.Is(err, server.ErrControlAbsent) {
		t.Errorf("the control channel of a private server answered: %v, %+v", err, identity)
	}
	if seen := client.Observe(ctx, dir); seen.State != client.StateAbsent {
		t.Errorf("Observe() of a private server's folder = %q (%s), want %q", seen.State, seen.Reason, client.StateAbsent)
	}
	if e.Address() != "" || e.Publishing() {
		t.Errorf("a private server listens at %q, publishing %t", e.Address(), e.Publishing())
	}
	if e.Dir() != dir {
		t.Errorf("Dir() = %q, want %q", e.Dir(), dir)
	}
	conn := client.InProcess(e.Services, nil)
	if _, err := configv1connect.NewConfigServiceClient(conn).Value(ctx, &configv1.ValueRequest{Key: serverconfig.Address}); err != nil {
		t.Errorf("ConfigService.Value in process failed: %v", err)
	}
	if work := e.Busy(ctx); !work.Idle() {
		t.Errorf("Busy() of a fresh server = %+v, want idle", work)
	}
	if !e.LetGo(ctx, client.NewIdentity("")) {
		t.Error("LetGo() refused on a server with no sessions")
	}
	window := client.NewIdentity("").ID()
	// The window's ask stream is looked for before the wait, so a wait that ended already says there is none, at once.
	waited, stop := context.WithCancel(ctx)
	stop()
	if err := e.AwaitDoctor(waited, window); !errors.Is(err, context.Canceled) {
		t.Errorf("AwaitDoctor() with no ask stream = %v, want the end of its wait", err)
	}
	if err := e.AwaitStatus(waited, window); !errors.Is(err, context.Canceled) {
		t.Errorf("AwaitStatus() with no ask stream = %v, want the end of its wait", err)
	}
	select {
	case <-e.Done():
		t.Fatal("Done() closed while the server runs")
	default:
	}
}

// TestAServerBesideTheFoldersServerTakesItsChatApps verifies that a server started to run the chat apps and scheduled jobs beside the
// folder's server publishes nothing, takes them although the folder's settings make its servers serve sessions only, and cannot also
// be dedicated.
func TestAServerBesideTheFoldersServerTakesItsChatApps(t *testing.T) {
	dir := isolateKernelEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("lifecycle:\n  sessions_only: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if e, err := embed(t.Context(), t, Embedding{Dir: dir, Schedules: true, Dedicated: true}); !errors.Is(err, errBeside) {
		if e != nil {
			halted(t, e)
		}
		t.Errorf("Embed(Schedules and Dedicated) = %v, want the refusal", err)
	}
	e := embedded(t, Embedding{Dir: dir, Schedules: true})
	if e.Address() != "" || e.Publishing() {
		t.Errorf("the server beside the folder's server listens at %q, publishing %t", e.Address(), e.Publishing())
	}
	if seen := observed(t, dir); seen.State != client.StateAbsent {
		t.Errorf("Observe() of the folder = %q (%s), want %q", seen.State, seen.Reason, client.StateAbsent)
	}
	if e.p.gw.ServesSessionsOnly() {
		t.Error("the server beside the folder's server serves sessions only, so nothing runs the folder's chat apps")
	}
	if !e.p.Config.GetBool(gatewayconfig.SessionsOnly) {
		t.Error("the folder's settings were not read, so the test proves nothing")
	}
}

// TestAPublishedServerIsObservedAsHosted verifies that an embedded server publishes its settings folder as embedded, registers this
// process as embedded with no supervisor, says where it serves to the program's log writer, and leaves the folder free when it stops.
func TestAPublishedServerIsObservedAsHosted(t *testing.T) {
	dir := isolateKernelEnv(t)
	logs := &lockedBuffer{}
	e := embedded(t, Embedding{Dir: dir, Logs: logs})
	ctx := t.Context()
	seen := observed(t, dir)
	switch {
	case seen.State != client.StateHosted, !seen.Identity.Embedded, seen.Identity.PID != os.Getpid():
		t.Fatalf("Observe() = %q (%s) by %d embedded %t, want hosted by this process", seen.State, seen.Reason, seen.Identity.PID,
			seen.Identity.Embedded)
	case seen.Identity.Supervisor != "":
		t.Errorf("the embedded server names the supervisor %q", seen.Identity.Supervisor)
	}
	if !e.Publishing() || e.Address() == "" || seen.Identity.Address != e.Address() {
		t.Errorf("publishing %t at %q, observed at %q", e.Publishing(), e.Address(), seen.Identity.Address)
	}
	if !slices.ContainsFunc(install.OfSettings(install.Processes(), dir), func(p install.Process) bool {
		return p.PID == os.Getpid() && p.Purpose == install.Embedded && p.Supervisor.Kind == ""
	}) {
		t.Error("this process is not registered as an embedded server with no supervisor")
	}
	if !slices.ContainsFunc(running.List(dir), func(p running.Process) bool {
		return p.PID == os.Getpid() && p.Purpose == running.AsEmbedded
	}) {
		t.Error("the process records of the settings folder name no embedded server")
	}
	if want := "icebath serving at " + e.Address() + "."; !strings.Contains(logs.String(), want) {
		t.Errorf("the program's log writer got %q, want a line %q", logs.String(), want)
	}
	if err := halted(t, e); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	var identity server.Identity
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); !errors.Is(err, server.ErrControlAbsent) {
		t.Errorf("the control channel answered after Stop: %v, %+v", err, identity)
	}
	if slices.ContainsFunc(install.OfSettings(install.Processes(), dir), func(p install.Process) bool { return p.PID == os.Getpid() }) {
		t.Error("the presence entry of the stopped server is still registered")
	}
}

// TestADedicatedServerKeepsTheFolder verifies that a dedicated server serves the folder's control channel and listens at the address
// the program asked for.
func TestADedicatedServerKeepsTheFolder(t *testing.T) {
	dir := isolateKernelEnv(t)
	e := embedded(t, Embedding{Dir: dir, Dedicated: true, Listen: "127.0.0.1:0"})
	ctx := t.Context()
	// The server is given helperWait to answer, instead of the two seconds a look with no deadline gets.
	asked, stop := context.WithTimeout(ctx, helperWait)
	defer stop()
	var identity server.Identity
	if err := server.Query(asked, dir, server.VerbIdentify, nil, &identity); err != nil {
		t.Fatalf("the control channel of a dedicated server did not answer: %v", err)
	}
	if identity.PID != os.Getpid() || identity.State != server.StateReady || identity.Address != e.Address() || identity.Supervisor != "" {
		t.Errorf("identify = %+v, want this process ready at %q with no supervisor", identity, e.Address())
	}
	if !e.Publishing() || !strings.HasPrefix(e.Address(), "127.0.0.1:") {
		t.Errorf("a dedicated server publishes %t at %q", e.Publishing(), e.Address())
	}
	if err := halted(t, e); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if err := server.Query(ctx, dir, server.VerbIdentify, nil, &identity); !errors.Is(err, server.ErrControlAbsent) {
		t.Errorf("the control channel answered after Stop: %v", err)
	}
}

// TestStopIsSafeTwiceAndAfterTheContextEnded verifies that the server stops when its context ends, reports a clean end, and takes Stop
// any number of times after that.
func TestStopIsSafeTwiceAndAfterTheContextEnded(t *testing.T) {
	dir := isolateKernelEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	e, err := embed(ctx, t, Embedding{Dir: dir, Private: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { within(t, "Stop()", func() { _ = e.Stop() }) })
	cancel()
	select {
	case <-e.Done():
	case <-time.After(helperWait):
		t.Fatal("the server did not stop after its context ended")
	}
	if err := e.Err(); err != nil {
		t.Errorf("Err() after the context ended = %v, want nil", err)
	}
	for range 2 {
		if err := halted(t, e); err != nil {
			t.Errorf("Stop() = %v, want nil", err)
		}
	}
	again := embedded(t, Embedding{Dir: dir, Private: true})
	if err := halted(t, again); err != nil {
		t.Errorf("Stop() = %v", err)
	}
	if err := halted(t, again); err != nil {
		t.Errorf("a second Stop() = %v", err)
	}
}

// TestAnEmbeddedServerTellsItsProgramInOrder verifies that a published server tells its program it publishes, and that its stop is the
// last event it sends.
func TestAnEmbeddedServerTellsItsProgramInOrder(t *testing.T) {
	dir := isolateKernelEnv(t)
	var mu sync.Mutex
	var heard []Event
	stopped := make(chan struct{})
	e, err := embed(t.Context(), t, Embedding{Dir: dir, Events: func(event Event) {
		mu.Lock()
		heard = append(heard, event)
		mu.Unlock()
		if event.Kind == EventStopped {
			close(stopped)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { within(t, "Stop()", func() { _ = e.Stop() }) })
	address := e.Address()
	if err := halted(t, e); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(helperWait):
		t.Fatal("no EventStopped arrived")
	}
	mu.Lock()
	defer mu.Unlock()
	published := slices.IndexFunc(heard, func(event Event) bool { return event.Kind == EventPublished })
	last := heard[len(heard)-1]
	switch {
	case published < 0:
		t.Errorf("no EventPublished among %+v", heard)
	case heard[published].Address != address:
		t.Errorf("EventPublished names %q, want %q", heard[published].Address, address)
	case last.Kind != EventStopped || last.Err != nil || last.Restart:
		t.Errorf("the last event is %+v, want a clean EventStopped", last)
	case slices.IndexFunc(heard, func(event Event) bool { return event.Kind == EventStopped }) != len(heard)-1:
		t.Errorf("EventStopped arrived before the last event: %+v", heard)
	}
}

// TestEventsArriveInOrderAndOnlyNoticesDrop verifies that events reach the program in the order they were posted while it receives
// slowly, that only notices are dropped, the oldest first, and that the next notice counts the drops.
func TestEventsArriveInOrderAndOnlyNoticesDrop(t *testing.T) {
	taken, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	// The receiver is let go however the test ends, so it never stays blocked behind a failure.
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var heard []Event
	out := newOutbox(func(event Event) {
		if event.Text == "notice 0" {
			close(taken)
			<-release
		}
		heard = append(heard, event)
		if event.Kind == EventStopped {
			close(stopped)
		}
	})
	out.notice("", "notice 0")
	select {
	case <-taken:
	case <-time.After(helperWait):
		t.Fatal("the outbox never delivered the first notice")
	}
	var posted []Event
	for i := 1; i <= 300; i++ {
		out.notice("", "notice "+strconv.Itoa(i))
		posted = append(posted, Event{Kind: EventNotice, Text: "notice " + strconv.Itoa(i)})
		if i%30 == 0 {
			event := Event{Kind: EventPublished, PID: i / 30}
			out.post(event)
			posted = append(posted, event)
		}
	}
	free()
	out.last(Event{Kind: EventStopped})
	select {
	case <-stopped:
	case <-time.After(helperWait):
		t.Fatal("the last event did not arrive")
	}
	select {
	case <-out.done:
	case <-time.After(helperWait):
		t.Fatal("the outbox never ended after its last event")
	}
	dropped := 300 - noticesWaiting
	want := []Event{{Kind: EventNotice, Text: "notice 0"}}
	for _, event := range posted {
		if number, ok := strings.CutPrefix(event.Text, "notice "); ok {
			if n, _ := strconv.Atoi(number); n <= dropped {
				continue
			}
		}
		want = append(want, event)
	}
	want = append(want, Event{Kind: EventStopped})
	if len(heard) != len(want) {
		t.Fatalf("%d events arrived, want %d", len(heard), len(want))
	}
	counted := 0
	for i, event := range heard {
		counted += event.Dropped
		if event.Kind != want[i].Kind || event.Text != want[i].Text || event.PID != want[i].PID {
			t.Fatalf("event %d is %+v, want %+v", i, event, want[i])
		}
		if event.Dropped > 0 && event.Text != "notice "+strconv.Itoa(dropped+1) {
			t.Errorf("%s counts %d dropped notices, want them on notice %d", event.Text, event.Dropped, dropped+1)
		}
	}
	if counted != dropped {
		t.Errorf("the notices count %d dropped, want %d", counted, dropped)
	}
	out.post(Event{Kind: EventPublished})
	out.mu.Lock()
	defer out.mu.Unlock()
	if len(out.waiting) != 0 {
		t.Error("an event posted after the last one was kept")
	}
	if silent := newOutbox(nil); !silent.shut {
		t.Error("an outbox with no receiver takes events")
	}
}

// TestTheProgramsCatalogsTranslateInProcess verifies that the catalogs a program carries are served by its embedded server.
func TestTheProgramsCatalogsTranslateInProcess(t *testing.T) {
	dir := isolateKernelEnv(t)
	e := embedded(t, Embedding{Dir: dir, Private: true, Locales: fstest.MapFS{
		"locales/es/custom.yaml": {Data: []byte("\"Custom greeting\": \"Saludo personalizado\"\n")},
	}})
	languages := languagesv1connect.NewLanguageServiceClient(client.InProcess(e.Services, nil))
	catalog, err := languages.Catalog(t.Context(), &languagesv1.CatalogRequest{Language: "es"})
	if err != nil {
		t.Fatalf("LanguageService.Catalog failed: %v", err)
	}
	if !slices.ContainsFunc(catalog.GetEntries(), func(entry *languagesv1.Entry) bool {
		return entry.GetKey() == "Custom greeting" && entry.GetText() == "Saludo personalizado"
	}) {
		t.Error("the catalog does not translate the words the program carries")
	}
}

// heldBy starts an embedded server with opts beside the server of the helper holder and fails the test unless the start returns the
// *Held that names that helper. A server that started all the same is stopped, and the failure says what it told its program.
func heldBy(t *testing.T, opts Embedding, holder *helping) {
	t.Helper()
	var mu sync.Mutex
	var told []string
	opts.Events = func(event Event) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, event.Kind+": "+event.Text)
	}
	e, err := embed(t.Context(), t, opts)
	if e != nil {
		halted(t, e)
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("Embed(%+v) beside the helper's server started a server, want *Held. It said: %q", opts, told)
	}
	held, ok := errors.AsType[*Held](err)
	if !ok {
		t.Fatalf("Embed(%+v) beside the helper's server = %v, want *Held", opts, err)
	}
	if seen := held.Observation; seen.Identity.PID != holder.cmd.Process.Pid {
		t.Errorf("*Held names process %d (%s), want the helper %d", seen.Identity.PID, seen.State, holder.cmd.Process.Pid)
	}
	if !errors.Is(err, server.ErrControlConflict) || !strings.HasSuffix(err.Error(), ".") {
		t.Errorf("*Held says %q", err)
	}
}

// TestASecondServerOfTheFolderAttachesInstead verifies that a server another program publishes refuses an embedded start on its folder
// that is not dedicated with *Held, and that a refused start leaves nothing behind.
func TestASecondServerOfTheFolderAttachesInstead(t *testing.T) {
	dir := isolateKernelEnv(t)
	holder := startHelper(t, "embedded", dir)
	holder.await(t, "helper ready")
	heldBy(t, Embedding{Dir: dir}, holder)
	if seen := observed(t, dir); seen.State != client.StateHosted || seen.Identity.PID != holder.cmd.Process.Pid {
		t.Errorf("the folder is %q by %d after the refused start, want hosted by the helper", seen.State, seen.Identity.PID)
	}
	// The refused start left the process free, so a private server starts beside the helper's.
	private := embedded(t, Embedding{Dir: dir, Private: true})
	if err := halted(t, private); err != nil {
		t.Errorf("Stop() = %v", err)
	}
	holder.stop(t)
}

// TestADedicatedServerTakesTheFolderOverAndHandsItBack verifies that a dedicated embedded server takes the folder over from a program that
// publishes it, as a standalone server does: the program hands it over and names this process, the folder's control channel names the
// dedicated server, and the program publishes the folder again once the dedicated server stopped, while the process that ran it lives on.
func TestADedicatedServerTakesTheFolderOverAndHandsItBack(t *testing.T) {
	dir := isolateKernelEnv(t)
	embedder := startHelper(t, "embedded", dir)
	embedder.await(t, "helper ready")
	embedder.await(t, "helper event "+EventPublished)
	e, err := embed(t.Context(), t, Embedding{Dir: dir, Dedicated: true, Listen: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("a dedicated Embed beside a program that publishes the folder = %v, want it to take the folder over", err)
	}
	t.Cleanup(func() { within(t, "Stop()", func() { _ = e.Stop() }) })
	yielded := embedder.await(t, "helper event "+EventYielded)
	if want := "helper event " + EventYielded + " " + strconv.Itoa(os.Getpid()); yielded != want {
		t.Errorf("the program that published the folder said %q, want %q", yielded, want)
	}
	seen := observed(t, dir)
	if seen.State != client.StateReady || seen.Identity.PID != os.Getpid() || seen.Identity.Embedded || seen.Identity.Address != e.Address() {
		t.Errorf("the folder is %q by %d at %q, embedded %t, want ready by this process's dedicated server at %q", seen.State,
			seen.Identity.PID, seen.Identity.Address, seen.Identity.Embedded, e.Address())
	}
	if !e.Publishing() {
		t.Error("the dedicated server that took the folder over does not publish it")
	}
	if !slices.ContainsFunc(install.OfSettings(install.Processes(), dir), func(p install.Process) bool {
		return p.PID == os.Getpid() && p.Purpose == install.Embedded && p.Dedicated && p.Keeps()
	}) {
		t.Error("this process is not registered as a dedicated embedded server that keeps the folder")
	}
	if err := halted(t, e); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	embedder.await(t, "helper event "+EventHosting)
	if seen := observed(t, dir); seen.State != client.StateHosted || seen.Identity.PID != embedder.cmd.Process.Pid {
		t.Errorf("the folder is %q by %d, want hosted again by the program %d", seen.State, seen.Identity.PID, embedder.cmd.Process.Pid)
	}
	embedder.stop(t)
}

// TestAServerThatKeepsTheFolderRefusesEveryEmbeddedStart verifies that a standalone server and a dedicated embedded server, which both
// keep the folder and never hand it over, refuse an embedded start and a dedicated one on their folder with *Held.
func TestAServerThatKeepsTheFolderRefusesEveryEmbeddedStart(t *testing.T) {
	for _, kind := range []string{"standalone", "dedicated"} {
		t.Run(kind, func(t *testing.T) {
			dir := isolateKernelEnv(t)
			var holder *helping
			if kind == "standalone" {
				holder = startHelper(t, kind, dir, serverconfig.AddressVariable+"=127.0.0.1:0")
				holder.await(t, servingLine)
			} else {
				holder = startHelper(t, kind, dir)
				holder.await(t, "helper ready")
			}
			for _, opts := range []Embedding{{Dir: dir}, {Dir: dir, Dedicated: true, Listen: "127.0.0.1:0"}} {
				heldBy(t, opts, holder)
			}
			if seen := observed(t, dir); seen.State != client.StateReady || seen.Identity.PID != holder.cmd.Process.Pid {
				t.Errorf("the folder is %q by %d after the refused starts, want ready by the helper %d", seen.State, seen.Identity.PID,
					holder.cmd.Process.Pid)
			}
			holder.stop(t)
		})
	}
}

// TestAStandaloneServerTakesTheFolderOverAndHandsItBack verifies that an embedded server hands its folder over to a standalone server
// that starts for it, and publishes the folder again once that server stops.
func TestAStandaloneServerTakesTheFolderOverAndHandsItBack(t *testing.T) {
	dir := isolateKernelEnv(t)
	embedder := startHelper(t, "embedded", dir)
	embedder.await(t, "helper ready")
	embedder.await(t, "helper event "+EventPublished)
	standalone := startHelper(t, "standalone", dir, serverconfig.AddressVariable+"=127.0.0.1:0")
	// The standalone server says where it serves only once it took the folder over, and that it failed otherwise, which fails the test
	// with the cause at once.
	standalone.await(t, servingLine)
	yielded := embedder.await(t, "helper event "+EventYielded)
	if want := "helper event " + EventYielded + " " + strconv.Itoa(standalone.cmd.Process.Pid); yielded != want {
		t.Errorf("the embedded server said %q, want %q", yielded, want)
	}
	standalone.stop(t)
	embedder.await(t, "helper event "+EventHosting)
	if seen := observed(t, dir); seen.State != client.StateHosted || seen.Identity.PID != embedder.cmd.Process.Pid {
		t.Errorf("the folder is %q by %d, want hosted again by the embedded server %d", seen.State, seen.Identity.PID,
			embedder.cmd.Process.Pid)
	}
	embedder.stop(t)
}

// TestHelperProcess serves a settings folder when a test runs the test binary as a second process: as an embedded server, published or
// dedicated, that prints where it serves and the events it hears, or as the standalone server, which says where it serves on its standard
// error. It stops once its standard input closes. Run as a test of this package, it does nothing.
func TestHelperProcess(t *testing.T) {
	kind, dir := os.Getenv(helperKind), os.Getenv(helperDir)
	switch kind {
	case "embedded", "dedicated":
		opts := Embedding{Dir: dir, Events: func(event Event) {
			fmt.Printf("helper event %s %d\n", event.Kind, event.PID)
		}}
		if kind == "dedicated" {
			opts.Dedicated, opts.Listen = true, "127.0.0.1:0"
		}
		e, err := Embed(context.Background(), opts)
		if err != nil {
			fmt.Println("helper failed", strings.ReplaceAll(err.Error(), "\n", " "))
			return
		}
		fmt.Println("helper ready", e.Address())
		io.Copy(io.Discard, os.Stdin)
		if err := e.Stop(); err != nil {
			fmt.Println("helper failed", strings.ReplaceAll(err.Error(), "\n", " "))
		}
	case "standalone":
		ctx, stop := context.WithCancel(context.Background())
		go func() {
			io.Copy(io.Discard, os.Stdin)
			stop()
		}()
		if err := run(ctx); err != nil {
			fmt.Println("helper failed", strings.ReplaceAll(err.Error(), "\n", " "))
		}
		stop()
	}
}

// helping is the test binary run as a second process that serves a settings folder.
type helping struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// lines carries what the helper printed on its standard output, and the line a standalone server prints on its standard error to say
	// where it serves. It is closed once both streams ended.
	lines  chan string
	stderr *lockedBuffer
	// seen holds the lines the helper printed that no await asked for yet
	seen []string
	once sync.Once
}

// servingLine opens the line a standalone server prints on its standard error once it serves.
const servingLine = "icebath serving at "

// startHelper runs the test binary as a second process that serves dir as kind says, with env added to this process's environment.
func startHelper(t *testing.T, kind, dir string, env ...string) *helping {
	t.Helper()
	// The helper has a timeout of its own, so a helper this test can no longer stop ends with its stacks instead of serving on.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.timeout="+(4*helperWait).String())
	cmd.Env = append(append(os.Environ(), helperKind+"="+kind, helperDir+"="+dir), env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	h := &helping{cmd: cmd, stdin: stdin, lines: make(chan string, 1024), stderr: &lockedBuffer{}}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var reading sync.WaitGroup
	reading.Go(func() {
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			h.lines <- lines.Text()
		}
	})
	// Standard error is kept whole for the failure messages, and only the serving line is passed on, so the log lines a server writes
	// there never fill the channel while no await reads it.
	reading.Go(func() {
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
			line := lines.Text()
			h.stderr.Write([]byte(line + "\n"))
			if strings.HasPrefix(line, servingLine) {
				h.lines <- line
			}
		}
	})
	go func() {
		reading.Wait()
		close(h.lines)
	}()
	t.Cleanup(func() { h.stop(t) })
	return h
}

// await returns the first line the helper printed, or prints, that starts with prefix, in whatever order the helper printed its lines.
// It fails the test when the helper fails, ends, or says nothing of the kind within helperWait.
func (h *helping) await(t *testing.T, prefix string) string {
	t.Helper()
	if i := slices.IndexFunc(h.seen, func(line string) bool { return strings.HasPrefix(line, prefix) }); i >= 0 {
		line := h.seen[i]
		h.seen = slices.Delete(h.seen, i, i+1)
		return line
	}
	timeout := time.NewTimer(helperWait)
	defer timeout.Stop()
	for {
		select {
		case line, ok := <-h.lines:
			switch {
			case !ok:
				t.Fatalf("the helper ended before it said %q: %s", prefix, h.stderr)
			case strings.HasPrefix(line, prefix):
				return line
			case strings.HasPrefix(line, "helper failed"):
				t.Fatalf("the helper failed: %s", strings.TrimPrefix(line, "helper failed "))
			default:
				h.seen = append(h.seen, line)
			}
		case <-timeout.C:
			t.Fatalf("the helper did not say %q within %s: %s", prefix, helperWait, h.stderr)
		}
	}
}

// stop closes the helper's standard input, which stops what it serves, and waits for it to end, killing it after helperWait.
func (h *helping) stop(t *testing.T) {
	t.Helper()
	h.once.Do(func() {
		h.stdin.Close()
		// A Go program told to quit writes the stack of every goroutine to its standard error, which the failure then shows. A system
		// with no such signal ends the helper at once.
		kill := time.AfterFunc(helperWait, func() {
			if h.cmd.Process.Signal(syscall.SIGQUIT) != nil {
				h.cmd.Process.Kill()
				return
			}
			time.AfterFunc(10*time.Second, func() { h.cmd.Process.Kill() })
		})
		defer kill.Stop()
		for line := range h.lines {
			if strings.HasPrefix(line, "helper failed") {
				t.Errorf("the helper failed: %s", strings.TrimPrefix(line, "helper failed "))
			}
		}
		if err := h.cmd.Wait(); err != nil {
			t.Errorf("the helper ended with %v: %s", err, h.stderr)
		}
	})
}

// lockedBuffer collects what a writer gets from several goroutines while a test reads it.
type lockedBuffer struct {
	mu   sync.Mutex
	kept bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kept.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kept.String()
}
