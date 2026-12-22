package icebath

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	serverserver "github.com/nickheyer/icebath/v2/internal/server/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

const (
	// helperKind says what the test binary serves when a test runs it as a second process, and helperDir says which settings folder.
	helperKind = "ICEBATH_ROOT_TEST_HELPER"
	helperDir  = "ICEBATH_ROOT_TEST_DIR"
	// bound is how long a test waits for any one step before it fails and says which step it was: far past what any step takes on a
	// loaded computer, and far short of the test binary's own timeout.
	bound = 2 * time.Minute
)

// isolation maps every user, cache and managed folder variable to its folder below one root, where a test points it.
var isolation = map[string]string{
	"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config", "XDG_CACHE_HOME": "home/cache",
	"XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata", "LocalAppData": "home/localappdata",
	profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed",
}

// lazyInstalls is the environment variable for the setting that lets a server download the programs and default extensions it misses.
// Every server in these tests runs with it off, so no server reaches the network on its own while it starts, and no download holds a
// profile folder at a moment a test cannot see.
const lazyInstalls = "ICEBATH_LAZY_INSTALLS"

// offline keeps the servers of these tests, and the helper processes they run, off the network: every outbound HTTP request goes to a
// proxy address nothing listens on, which refuses it at once, and only this computer's own addresses, where the tests serve their mock
// provider and their servers, are reached directly. A command that would download or look something up fails at once with its own
// words, instead of waiting out a network that a sandbox may silently drop.
var offline = map[string]string{
	"HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1", "ALL_PROXY": "http://127.0.0.1:1",
	"NO_PROXY": "127.0.0.1,localhost,::1",
}

// TestMain keeps every test and example in the package away from the user's own folders and from the network's downloads, and serves a
// settings folder instead of testing when a test runs the test binary as a second process (startHelper). The folders it made are gone
// when it ends, and a run that cannot remove them fails and says that.
func TestMain(m *testing.M) {
	if kind := os.Getenv(helperKind); kind != "" {
		code := helper(kind, os.Getenv(helperDir))
		// The process-wide self-test of file notifications leaves a folder in the temporary folder when the process ends while it runs.
		fsx.EndWatchProof()
		os.Exit(code)
	}
	root, err := os.MkdirTemp("", "icebath-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for name, folder := range isolation {
		os.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	os.Setenv(config.ManagedSystemEnv, "")
	os.Setenv(lazyInstalls, "false")
	// A server password in this test run's environment would decide what password every server these tests start takes.
	os.Unsetenv(serverconfig.TokenVariable)
	for name, value := range offline {
		os.Setenv(name, value)
	}
	code := m.Run()
	fsx.EndWatchProof()
	if err := fsx.RemoveTree(root); err != nil {
		fmt.Fprintln(os.Stderr, "The test folder "+root+" could not be removed: "+err.Error())
		code = max(code, 1)
	}
	os.Exit(code)
}

// isolated points the test's environment at its own folders and returns the settings folder ICEBATH_HOME points at there, which does
// not exist yet.
func isolated(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, folder := range isolation {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	return filepath.Join(root, "icebath")
}

// timed returns a context the test's own steps run under, which ends after bound so a regression fails in minutes at most.
func timed(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	t.Cleanup(cancel)
	return ctx
}

// serving starts an embedded server for the test with opts and stops it when the test ends. Its start is bounded as a step is, and the
// server lives as long as the test, however long the subtests that share it take together.
func serving(t *testing.T, opts ServerOptions) *Server {
	t.Helper()
	started := step(t, "start of an embedded server")
	life, end := context.WithCancel(context.Background())
	bounded := time.AfterFunc(bound, end)
	srv, err := Start(life, opts)
	late := !bounded.Stop()
	started()
	switch {
	case err != nil:
		end()
		t.Fatalf("Start(%+v) failed: %v", opts, err)
	case late:
		srv.Stop()
		end()
		t.Fatalf("Start(%+v) took longer than %s", opts, bound)
	}
	t.Cleanup(func() {
		stopped := step(t, "stop of the embedded server of "+srv.Dir())
		srv.Stop()
		end()
		stopped()
	})
	return srv
}

// span is one step of a test and how long it took.
type span struct {
	what string
	took time.Duration
}

// clock keeps how long the steps of one test took.
type clock struct {
	mu    sync.Mutex
	spans []span
}

// clocks holds the clock of each test that is running, by its *testing.T.
var clocks sync.Map

// slowest is how many steps a failed test lists.
const slowest = 20

// step starts timing the step what of t and returns what ends it. When t fails, the slowest steps it timed are logged with how long
// each took, longest first, so a slow or stuck run shows where its time went. It may be called from any goroutine of the test.
func step(t *testing.T, what string) func() {
	began := time.Now()
	held, loaded := clocks.LoadOrStore(t, &clock{})
	c := held.(*clock)
	if !loaded {
		t.Cleanup(func() {
			clocks.Delete(t)
			if t.Failed() {
				c.log(t)
			}
		})
	}
	return func() {
		took := time.Since(began)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.spans = append(c.spans, span{what: what, took: took})
	}
}

// log logs the slowest steps of the clock's test, longest first.
func (c *clock) log(t *testing.T) {
	c.mu.Lock()
	spans := slices.Clone(c.spans)
	c.mu.Unlock()
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(b.took, a.took) })
	for _, s := range spans[:min(slowest, len(spans))] {
		t.Logf("took %s: %s", s.took.Round(time.Millisecond), s.what)
	}
}

// helper serves the settings folder dir as kind says and returns the exit status: an embedded server that publishes the folder, a
// dedicated one that keeps it like a standalone server, or a claimant, an embedded server that waits for the process holding the folder
// to stop hosting it and then serves it. It prints what it publishes and every event it hears, and stops once its standard input
// closes.
func helper(kind, dir string) int {
	opts := ServerOptions{Dir: dir, Events: func(event Event) {
		fmt.Printf("helper event %s %d %s\n", event.Kind, event.PID, event.Address)
		switch event.Kind {
		case EventPublished, EventClaimed, EventHosting:
			fmt.Println("helper publishes", event.Address)
		}
	}}
	// life ends once standard input closes, which ends what a claimant waits for as well.
	life, stop := context.WithCancel(context.Background())
	defer stop()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	var srv *Server
	var err error
	switch kind {
	case "embedded":
		srv, err = Start(context.Background(), opts)
	case "dedicated":
		opts.Dedicated, opts.Listen = true, "127.0.0.1:0"
		srv, err = Start(context.Background(), opts)
	case "claimant":
		srv, err = claimant(life, opts)
	default:
		fmt.Println("helper failed", "unknown helper kind "+kind)
		return 2
	}
	if err != nil {
		fmt.Println("helper failed", strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	fmt.Println("helper ready", srv.Address())
	<-closed
	if err := srv.Stop(); err != nil {
		fmt.Println("helper failed", strings.ReplaceAll(err.Error(), "\n", " "))
		return 1
	}
	return 0
}

// claimantRounds bounds how often a claimant starts again after it found the settings folder held, so a holder that keeps the folder
// fails the helper instead of keeping it busy.
const claimantRounds = 5

// claimant starts an embedded server for the settings folder in opts. While another process holds the folder and takes its clients, the
// start fails with *HeldError: the claimant prints helper held with the holder's ID, follows how the holder hosts the folder until it
// stops hosting it, and starts again. ctx bounds the waits between the starts, and the server it returns lives until it stops.
func claimant(ctx context.Context, opts ServerOptions) (*Server, error) {
	for round := 1; ; round++ {
		srv, err := Start(context.Background(), opts)
		held, ok := errors.AsType[*HeldError](err)
		if !ok || round == claimantRounds {
			return srv, err
		}
		fmt.Println("helper held", held.Observation.Server.PID)
		if err := hostLeaves(ctx, opts.Dir); err != nil {
			return nil, err
		}
	}
}

// hostLeaves follows the process hosting the folder dir, over its own connection through the folder's control channel, and returns
// once that process stops hosting it. It prints helper following with the host's ID once it follows it, and returns at once when no
// process hosts the folder any more, which the next start then finds free. It fails only when ctx ends.
func hostLeaves(ctx context.Context, dir string) error {
	conn, _, release, err := client.Local(ctx, dir, nil)
	if err != nil {
		return ctx.Err()
	}
	defer release()
	stream, err := serverv1connect.NewServerServiceClient(conn).Hosting(ctx, &serverv1.HostingRequest{})
	if err != nil {
		return ctx.Err()
	}
	defer stream.Close()
	for following := false; ; following = true {
		event, err := stream.Receive()
		switch {
		case err != nil, event.GetLeaving():
			return ctx.Err()
		case !following:
			fmt.Println("helper following", event.GetPid())
		}
	}
}

// helping is the test binary run as a second process that serves a settings folder.
type helping struct {
	// kind is what the helper serves, which names its steps on the test's clock
	kind   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	stderr *lockedBuffer
	// seen holds the lines the helper printed that no await asked for yet
	seen []string
	once sync.Once
}

// startHelper runs the test binary as a second process that serves dir as kind says, with env added to this process's environment. The
// icebath program is never run: the second process is the test binary, which TestMain turns into the helper.
func startHelper(t *testing.T, kind, dir string, env ...string) *helping {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	// The helper is told its folder outright. ICEBATH_HOME stays out of its environment: a test binary refuses to open a session store
	// inside the folder ICEBATH_HOME named when it started, which guards the user's own folder, and the folder a test isolates is the
	// very one the helper serves.
	inherited := slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, profile.HomeEnv+"=") })
	cmd.Env = append(append(inherited, helperKind+"="+kind, helperDir+"="+dir), env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	h := &helping{kind: kind, cmd: cmd, stdin: stdin, lines: make(chan string, 1024), stderr: &lockedBuffer{}}
	cmd.Stderr = h.stderr
	started := step(t, "start of the "+kind+" helper process")
	err = cmd.Start()
	started()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(h.lines)
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			h.lines <- lines.Text()
		}
	}()
	t.Cleanup(func() { h.stop(t) })
	return h
}

// await returns the first line the helper printed, or prints, that starts with prefix, in whatever order the helper printed its lines.
// It fails the test when the helper fails, ends, or does not print such a line within bound.
func (h *helping) await(t *testing.T, prefix string) string {
	t.Helper()
	defer step(t, "wait for the "+h.kind+" helper to say "+strings.TrimSpace(prefix))()
	if i := slices.IndexFunc(h.seen, func(line string) bool { return strings.HasPrefix(line, prefix) }); i >= 0 {
		line := h.seen[i]
		h.seen = slices.Delete(h.seen, i, i+1)
		return line
	}
	timeout := time.NewTimer(bound)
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
			t.Fatalf("the helper did not say %q within %s: %s", prefix, bound, h.stderr)
		}
	}
}

// pid returns the helper's process ID.
func (h *helping) pid() int {
	return h.cmd.Process.Pid
}

// leave closes the helper's standard input, which starts to stop what it serves, and returns at once. stop waits for the helper to end.
func (h *helping) leave() {
	h.stdin.Close()
}

// stop closes the helper's standard input, which stops what it serves, and waits for it to end, killing it after bound.
func (h *helping) stop(t *testing.T) {
	t.Helper()
	h.once.Do(func() {
		defer step(t, "stop of the "+h.kind+" helper")()
		h.stdin.Close()
		kill := time.AfterFunc(bound, func() { h.cmd.Process.Kill() })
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

// listing answers ProfileService.List with the profiles a server on another computer has, the first one active.
type listing struct {
	profilev1connect.UnimplementedProfileServiceHandler
	names []string
}

func (l listing) Mount(services *connect.Server) {
	profilev1connect.RegisterProfileServiceHandler(services, l)
}

func (l listing) List(context.Context, *profilev1.ListRequest) (*profilev1.ListResponse, error) {
	answer := &profilev1.ListResponse{}
	for i, name := range l.names {
		answer.Profiles = append(answer.Profiles, &profilev1.Profile{Name: name, Active: i == 0})
	}
	if len(l.names) > 0 {
		answer.Active = l.names[0]
	}
	return answer, nil
}

// distant is an icebath server that a client on another computer reaches: the server's own ServerService behind the server password
// at an http address, which takes HTTP/1.1 and unencrypted HTTP/2 like a server.
type distant struct {
	web *httptest.Server
	srv *server.Server
	// password is the server password, and asked counts the requests the server got
	password string
	mu       sync.Mutex
	asked    int
	// down refuses every connection while it is set, like a server that does not answer
	down bool
}

// remoteServer starts a server on another computer with password and the profiles names, for the test.
func remoteServer(t *testing.T, password string, names ...string) *distant {
	t.Helper()
	return remoteServing(t, password, listing{names: names})
}

// remoteServing starts a server on another computer with password that serves the services of registrants beside its ServerService, for
// the test. One of them answers ProfileService.List, as listing does.
func remoteServing(t *testing.T, password string, registrants ...server.Registrant) *distant {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	for _, registrant := range registrants {
		srv.Register(registrant)
	}
	serverserver.Register(srv)
	t.Cleanup(func() { srv.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir(profile.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv.Services())
	e := &distant{srv: srv, password: password}
	e.web = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.asked++
		down := e.down
		e.mu.Unlock()
		if down {
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					conn.Close()
					return
				}
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if _, given, ok := r.BasicAuth(); !ok || given != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="icebath"`)
			http.Error(w, "Invalid password.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	e.web.Config.Protocols = new(http.Protocols)
	e.web.Config.Protocols.SetHTTP1(true)
	e.web.Config.Protocols.SetUnencryptedHTTP2(true)
	e.web.Start()
	t.Cleanup(e.web.Close)
	return e
}

// link returns the address a client dials the server at, with its password.
func (e *distant) link(t *testing.T) string {
	t.Helper()
	linked, err := Normalize(e.web.URL, e.password)
	if err != nil {
		t.Fatal(err)
	}
	return linked
}

// answer has the server answer or refuse every connection.
func (e *distant) answer(up bool) {
	e.mu.Lock()
	e.down = !up
	e.mu.Unlock()
	if !up {
		e.web.CloseClientConnections()
	}
}
