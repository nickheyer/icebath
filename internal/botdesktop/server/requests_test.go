package server

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
)

// sentOnce verifies that send with the request ID request-a takes effect, that the same request sent again after undo put back what it
// changed gets the first answer and takes no effect, and that send with the request ID request-b and with none takes effect again. took
// reports whether the change is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), took func() bool, undo func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if !took() {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if took() {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if !took() {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// answeredOnce verifies that a request sent twice with the request ID request-a gets the first answer the second time, also after change
// altered what it reads, and that the same request with another request ID, and with none, runs again and is answered for what change
// left.
func answeredOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), change func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	change()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := send(id); err != nil || proto.Equal(answer, first) {
			t.Errorf("%s: the request with request ID %q = %v, %v, want it run again and answered for what changed", what, id, answer, err)
		}
	}
}

// own returns a DesktopService of its own over f's desktop, and a client of it in this process, so a test reads the asks and tickets
// the service holds.
func own(t *testing.T, f fixture) (*service, botdesktopv1connect.DesktopServiceClient) {
	t.Helper()
	s := &service{config: f.cfg, desktop: f.desktop, verbs: f.verbs, passwords: map[string]chan string{}, tickets: map[string]ticket{}}
	services := connect.NewServer()
	botdesktopv1connect.RegisterDesktopServiceHandler(services, s)
	return s, botdesktopv1connect.NewDesktopServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// imaging is a sandbox whose image switch is pending, which counts the decisions made on it.
type imaging struct{ decided *atomic.Int32 }

func (i imaging) Backends() []terminal.Backend {
	return []terminal.Backend{{Name: "imaging", Title: "Imaging sandbox",
		Switch: func(*config.Config) *terminal.Switch {
			return &terminal.Switch{Current: "plain", Target: "desktop", Sandboxes: []string{"one"}}
		},
		Decide: func(_ *config.Config, s *terminal.Switch, approve bool) (string, error) {
			i.decided.Add(1)
			if approve {
				return s.Target, nil
			}
			return s.Current, nil
		}}}
}

// composeImaging is compose with the imaging sandbox as the place the agent's commands run.
func composeImaging(t *testing.T, decided *atomic.Int32) fixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.ManagedDirEnv, filepath.Join(home, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	t.Setenv("TERMINAL_ENV", "imaging")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	empty := filepath.Join(home, "bin")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	cfg := config.New(filepath.Join(home, "icebath"))
	host := terminal.New(cfg, hooks.New(cfg))
	host.Register(imaging{decided: decided})
	desktop := botdesktop.New(cfg, host, browser.New(cfg, packages.New(cfg)))
	srv := server.New(cfg)
	verbs := Register(srv, cfg, desktop)
	t.Cleanup(func() {
		srv.Close()
		desktop.Close()
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return fixture{srv: srv, verbs: verbs, desktop: desktop, cfg: cfg.In("default")}
}

// TestDesktopChangesAnswerARepeatOnce verifies, for Stop, Thumbnail, Password and Observe, that a request sent again with the same
// request ID gets the first answer and does nothing twice, also after what it changed was put back or what it reads changed, and that
// the same request with another request ID, and with none, acts again.
func TestDesktopChangesAnswerARepeatOnce(t *testing.T) {
	f := compose(t)
	ctx := t.Context()
	a := f.client(windowA)
	take := func() {
		if _, err := f.desktop.Take(f.cfg, windowB, "checking"); err != nil {
			t.Fatal(err)
		}
	}
	take()
	sentOnce(t, "Stop", func(id string) (*botdesktopv1.StopReply, error) {
		return a.Stop(ctx, &botdesktopv1.StopRequest{Force: true, RequestId: id})
	}, func() bool { return f.holder() == botdesktop.Agent }, take)

	if _, err := f.desktop.Release(f.cfg, botdesktop.Handback{}); err != nil {
		t.Fatal(err)
	}
	answeredOnce(t, "Thumbnail", func(id string) (*botdesktopv1.ThumbnailReply, error) {
		return a.Thumbnail(ctx, &botdesktopv1.ThumbnailRequest{RequestId: id})
	}, take)

	s, c := own(t, f)
	answer := make(chan string, 1)
	s.passwords["ask"] = answer
	sentOnce(t, "Password", func(id string) (*botdesktopv1.PasswordReply, error) {
		return c.Password(ctx, &botdesktopv1.PasswordRequest{Id: "ask", Password: "secret", RequestId: id})
	}, func() bool { return len(answer) == 1 }, func() { <-answer })

	// The desktop reads as running while the launcher it records is alive and published a display: this test's own process stands in.
	dir := botdesktop.StateDir(f.cfg)
	pid := os.Getpid()
	born, ok := terminal.StartTime(pid)
	if !ok {
		t.Fatal("the start time of this process cannot be read")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "launcher.pid"), []byte(strconv.Itoa(pid)+" "+strconv.FormatInt(born, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(filepath.Join(dir, "launcher.pid")) })
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte("DISPLAY=:99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tickets := func() int {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.tickets)
	}
	seen := 0
	sentOnce(t, "Observe", func(id string) (*botdesktopv1.ObserveReply, error) {
		return c.Observe(ctx, &botdesktopv1.ObserveRequest{Viewer: windowA, RequestId: id})
	}, func() bool { return tickets() > seen }, func() { seen = tickets() })
}

// TestDesktopSwitchAnswersARepeatOnce verifies that a decision on a pending sandbox image switch sent again with the same request ID gets
// the first answer and is not made twice, and that another request ID, and none, make it again.
func TestDesktopSwitchAnswersARepeatOnce(t *testing.T) {
	var decided atomic.Int32
	f := composeImaging(t, &decided)
	a := f.client(windowA)
	seen := int32(0)
	sentOnce(t, "Switch", func(id string) (*botdesktopv1.SwitchReply, error) {
		return a.Switch(t.Context(), &botdesktopv1.SwitchRequest{RequestId: id})
	}, func() bool { return decided.Load() > seen }, func() { seen = decided.Load() })
}

// TestAnInstallSentAgainFollowsTheFirst verifies that a refused install keeps nothing a repeat follows, that an install stream sent
// again with the request ID of an install follows it from its first event, without a password ask the install already has an answer
// for, to the outcome the first stream gets, also once the install is over, and that another request ID, another profile, and no request
// ID start an install of their own.
func TestAnInstallSentAgainFollowsTheFirst(t *testing.T) {
	f := compose(t)
	a := f.client(windowA)
	for range 2 {
		stream, err := a.Install(t.Context(), &botdesktopv1.InstallRequest{RequestId: "request-a"})
		if err == nil {
			_, err = stream.Receive()
			stream.Close()
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Install on a computer without a package manager = %v, want it refused each time it is sent", err)
		}
	}

	s := &service{passwords: map[string]chan string{}}
	run, first := s.begun("default", "request-a")
	if !first {
		t.Fatal("the first install with a request ID was not new")
	}
	if again, first := s.begun("default", "request-a"); first || again != run {
		t.Fatal("an install sent again with its request ID started another one, want it to follow the first")
	}
	for _, other := range [][2]string{{"default", "request-b"}, {"work", "request-a"}, {"default", ""}} {
		if started, first := s.begun(other[0], other[1]); !first || started == run {
			t.Errorf("an install for profile %q with request ID %q follows another one, want one of its own", other[0], other[1])
		}
	}
	s.passwords["waiting"] = make(chan string, 1)
	command := &botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Command{Command: "apt-get install -y xvfb"}}
	answered := &botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Password{Password: "answered"}}
	line := &botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Line{Line: "Reading package lists"}}
	asked := &botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Password{Password: "waiting"}}
	done := &botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Done{Done: &botdesktopv1.InstallDone{Code: 0}}}
	run.add(command)
	run.add(answered)
	sent := make(chan *botdesktopv1.InstallEvent, 16)
	followed := make(chan error, 1)
	go func() {
		followed <- run.follow(t.Context(), func(event *botdesktopv1.InstallEvent) error {
			sent <- event
			return nil
		}, s.asking)
	}()
	run.add(line)
	run.add(asked)
	run.add(done)
	run.close(nil)
	if err := <-followed; err != nil {
		t.Fatalf("a stream that follows an install that ended = %v, want nil", err)
	}
	close(sent)
	want := []*botdesktopv1.InstallEvent{command, line, asked, done}
	var got []*botdesktopv1.InstallEvent
	for event := range sent {
		got = append(got, event)
	}
	if len(got) != len(want) {
		t.Fatalf("a stream that follows an install got %v, want %v", got, want)
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("event %d of a stream that follows an install = %v, want %v", i, got[i], want[i])
		}
	}
	late := 0
	if err := run.follow(t.Context(), func(*botdesktopv1.InstallEvent) error { late++; return nil }, s.asking); err != nil || late != len(want) {
		t.Errorf("a stream that follows an install after it ended got %d events and %v, want %d and nil", late, err, len(want))
	}

	refused, _ := s.begun("default", "request-c")
	s.forget(refused)
	refusal := errors.New("refused")
	refused.close(refusal)
	if err := refused.follow(t.Context(), func(*botdesktopv1.InstallEvent) error { return nil }, s.asking); !errors.Is(err, refusal) {
		t.Errorf("a stream that follows a refused install = %v, want the refusal", err)
	}
	if again, first := s.begun("default", "request-c"); !first || again == refused {
		t.Error("a refused install was kept, so the same request ID sent again follows the refusal instead of asking again")
	}
}
