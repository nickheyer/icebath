package client

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// lone gives the test its own settings folder, inside home, cache, config and managed folders that only the test uses, so the process
// registry, the update lock and the service definitions the test meets belong to the test and nothing else. The folder path is short
// enough for the folder's own control socket.
func lone(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "ib")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for name, folder := range map[string]string{
		"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config", "XDG_CACHE_HOME": "home/cache",
		"XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata", "LocalAppData": "home/localappdata",
		config.HomeVariable: "s", config.ManagedDirEnv: "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(serverconfig.APIKeyVariable, "")
	os.Unsetenv(serverconfig.APIKeyVariable)
	dir := filepath.Join(root, "s")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The test uses the folder's resolved path, since the control channel checks report that path.
	return fsx.Resolved(dir)
}

// serverOf returns an in-process server for the settings folder dir with the ServerService mounted, on its default profile.
func serverOf(t *testing.T, dir string) (*server.Server, *config.Config) {
	t.Helper()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	serverserver.Register(srv)
	t.Cleanup(func() { srv.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return srv, cfg
}

// hosting publishes an in-process server as the host of the settings folder dir, as a program with an embedded server does.
func hosting(t *testing.T, dir string) (*server.Server, *server.Hosted) {
	t.Helper()
	srv, _ := serverOf(t, dir)
	host, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	return srv, host
}

// registered records pid in the process registry as a live server for the settings folder dir, and keeps the record live by holding
// its lock in this process until the test ends.
func registered(t *testing.T, dir string, pid int) {
	t.Helper()
	key := "test-" + strconv.Itoa(pid)
	folder := filepath.Join(install.Cache(), "processes")
	release, ok, err := fsx.TryLock(filepath.Join(folder, key+".lock"))
	if err != nil || !ok {
		t.Fatalf("lock the registry record: %v, %v", ok, err)
	}
	t.Cleanup(release)
	record, err := json.Marshal(install.Process{PID: pid, Purpose: install.Server, Install: install.ID(), Settings: dir, Since: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.Write(filepath.Join(folder, key+".json"), record, 0o600); err != nil {
		t.Fatal(err)
	}
}

// updateHeld takes this installation's update lock, like an update in progress, until the returned function runs.
func updateHeld(t *testing.T) func() {
	t.Helper()
	unlock, ok, err := fsx.TryLock(filepath.Join(install.Cache(), "installs", install.ID(), "update.lock"))
	if err != nil || !ok {
		t.Fatalf("lock the update: %v, %v", ok, err)
	}
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)
	return release
}

// ownAddress returns an IPv4 address that a network interface on this computer owns, other than a loopback or link-local address,
// when there is such an address.
func ownAddress() (string, bool) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return "", false
	}
	for _, owned := range addresses {
		prefix, err := netip.ParsePrefix(owned.String())
		if err != nil {
			continue
		}
		if addr := prefix.Addr(); !addr.IsLoopback() && !addr.IsLinkLocalUnicast() && addr.Is4() {
			return addr.String(), true
		}
	}
	return "", false
}

func TestNextSaysWhatEveryStateLeadsTo(t *testing.T) {
	stopped := install.Unit{Supervisor: install.Supervisor{Kind: install.Systemd}}
	for _, c := range []struct {
		name string
		seen Observation
		want string
	}{
		{"absent with no service", Observation{State: StateAbsent}, ActServeHere},
		{"absent while the service starts", Observation{State: StateAbsent, ServiceMayStart: true}, ActWaitService},
		{"absent with a stopped service", Observation{State: StateAbsent, Service: stopped}, ActStartService},
		{"starting", Observation{State: StateStarting}, ActWaitOwner},
		{"draining", Observation{State: StateDraining}, ActWaitOwner},
		{"ready", Observation{State: StateReady}, ActAttach},
		{"hosted", Observation{State: StateHosted}, ActAttach},
		{"incompatible", Observation{State: StateIncompatible}, ActRejectVersion},
		{"inaccessible", Observation{State: StateInaccessible}, ActRejectAccess},
		{"conflict", Observation{State: StateConflict}, ActRejectConflict},
		{"ready during an update", Observation{State: StateReady, UpdatePaused: true}, ActWaitUpdate},
		{"absent during an update", Observation{State: StateAbsent, UpdatePaused: true}, ActWaitUpdate},
		{"conflict during an update", Observation{State: StateConflict, UpdatePaused: true}, ActWaitUpdate},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, err := Next(c.seen); err != nil || got != c.want {
				t.Fatalf("Next(%+v) = %q, %v, want %q", c.seen, got, err, c.want)
			}
		})
	}
	for _, state := range []string{"", "paused"} {
		got, err := Next(Observation{State: state})
		if !errors.Is(err, ErrUnknownState) || got != "" || !strings.Contains(err.Error(), strconv.Quote(state)) {
			t.Errorf("Next(state %q) = %q, %v, want ErrUnknownState naming the state", state, got, err)
		}
	}
}

func TestOlderAndOutdatedCompareWithThisBuild(t *testing.T) {
	here := install.Running()
	for _, c := range []struct {
		name  string
		seen  Observation
		older bool
	}{
		{"an older protocol", Observation{State: StateIncompatible, Identity: server.Identity{Protocol: server.ControlProtocol - 1}}, true},
		{"the same protocol", Observation{State: StateIncompatible, Identity: server.Identity{Protocol: server.ControlProtocol}}, false},
		{"a newer protocol", Observation{State: StateIncompatible, Identity: server.Identity{Protocol: server.ControlProtocol + 1}}, false},
		{"a ready server", Observation{State: StateReady, Identity: server.Identity{Protocol: server.ControlProtocol - 1}}, false},
	} {
		if got := c.seen.Older(); got != c.older {
			t.Errorf("Older() for %s = %v, want %v", c.name, got, c.older)
		}
	}
	for _, c := range []struct {
		name     string
		identity server.Identity
		outdated bool
	}{
		{"no answer", server.Identity{Version: "other"}, false},
		{"this build", server.Identity{Instance: "a", Version: here.Version, Commit: here.Commit}, false},
		{"another version", server.Identity{Instance: "a", Version: here.Version + "-other", Commit: here.Commit}, true},
		{"another commit", server.Identity{Instance: "a", Version: here.Version, Commit: here.Commit + "0"}, true},
	} {
		if got := (Observation{Identity: c.identity}).Outdated(); got != c.outdated {
			t.Errorf("Outdated() for %s = %v, want %v", c.name, got, c.outdated)
		}
	}
}

func TestAnUnsafeChannelSaysItsRepair(t *testing.T) {
	if got := (&Unsafe{Reason: "r", Detail: "The socket is open."}).Error(); got != "The socket is open." {
		t.Errorf("Unsafe without a fix = %q", got)
	}
	fixed := &Unsafe{Reason: "r", Detail: "The socket is open.", Fix: "Run chmod 600 x."}
	if got := fixed.Error(); got != "The socket is open. Run chmod 600 x." {
		t.Errorf("Unsafe with a fix = %q", got)
	}
}

func TestATicketGoesOnlyToAnAddressOfThisComputer(t *testing.T) {
	cases := []struct {
		address string
		local   bool
	}{
		{"127.0.0.1:7781", true},
		{"[::1]:7781", true},
		{"0.0.0.0:7781", true},
		{"[::]:7781", true},
		{":7781", true},
		{"192.0.2.1:7781", false},
		{"server-a.example:7781", false},
		{"localhost:7781", false},
		{"127.0.0.1", false},
		{"127.0.0.1:0", false},
		{"127.0.0.1:65536", false},
		{"127.0.0.1:port", false},
		{"", false},
	}
	if own, ok := ownAddress(); ok {
		cases = append(cases, struct {
			address string
			local   bool
		}{net.JoinHostPort(own, "7781"), true})
	}
	for _, c := range cases {
		if got := local(c.address); got != c.local {
			t.Errorf("local(%q) = %v, want %v", c.address, got, c.local)
		}
	}
}

func TestSameComputer(t *testing.T) {
	cases := []struct {
		address string
		here    bool
	}{
		{"", true},
		{"127.0.0.1:7781", true},
		{"http://127.0.0.1:7781", true},
		{"http://[::1]:7781", true},
		{"[::1]", true},
		{"http://x:secret@127.0.0.1:7781", true},
		{"localhost:7781", true},
		{"http://LOCALHOST:7781", true},
		{"0.0.0.0:7781", true},
		{"[::ffff:127.0.0.1]:7781", true},
		{"unix:///run/icebath/server.sock", true},
		{"  127.0.0.1:7781  ", true},
		{"https://server-a.example:7781", false},
		{"server-a.example", false},
		{"203.0.113.7:7781", false},
		{"http://192.0.2.1", false},
	}
	if own, ok := ownAddress(); ok {
		cases = append(cases, struct {
			address string
			here    bool
		}{"http://" + net.JoinHostPort(own, "7781"), true})
	}
	for _, c := range cases {
		if got := SameComputer(c.address); got != c.here {
			t.Errorf("SameComputer(%q) = %v, want %v", c.address, got, c.here)
		}
	}
}

func TestAFolderNobodyServesIsAbsent(t *testing.T) {
	dir := lone(t)
	seen := Observe(limited(t), dir)
	if seen.State != StateAbsent || seen.Reason != "" || seen.Why != nil || seen.UpdatePaused || seen.Service.Kind != "" ||
		seen.ServiceMayStart {
		t.Fatalf("Observe on an empty folder = %+v, want absent with nothing to say", seen)
	}
	if action, err := Next(seen); err != nil || action != ActServeHere {
		t.Fatalf("Next(absent) = %q, %v, want %q", action, err, ActServeHere)
	}
	if named, ok := refusedOwner(dir); ok || named != nil {
		t.Fatalf("refusedOwner on a folder with no server = %v, %v, want nothing", named, ok)
	}
	if got := starting(dir, seen); got != 0 {
		t.Fatalf("starting on a folder with no server = %d, want 0", got)
	}
}

func TestARegisteredServerThatHasNotPublishedIsStarting(t *testing.T) {
	dir := lone(t)
	other := os.Getppid()
	registered(t, dir, other)
	seen := Observe(limited(t), dir)
	if seen.State != StateStarting || seen.Reason != ReasonUnpublished || seen.Identity.PID != other {
		t.Fatalf("Observe with a registered server = %+v, want starting, %q, process %d", seen, ReasonUnpublished, other)
	}
	if action, err := Next(seen); err != nil || action != ActWaitOwner {
		t.Fatalf("Next(starting) = %q, %v, want %q", action, err, ActWaitOwner)
	}
	if got := starting(dir, Observation{}); got != other {
		t.Errorf("starting with no answer = %d, want the registered %d", got, other)
	}
	if got := starting(dir, Observation{Identity: server.Identity{PID: 42}}); got != 42 {
		t.Errorf("starting with an answer = %d, want 42", got)
	}
	if !hostProcessAlive(dir, other) || hostProcessAlive(dir, 0) || hostProcessAlive(dir, os.Getpid()) {
		t.Errorf("hostProcessAlive does not name exactly the registered process")
	}
	named, ok := refusedOwner(dir)
	want, wantOK := server.ProbeRefusedOwner(other)
	if ok != wantOK || ok && (named.PID != other || named.Reason != want.Reason) {
		t.Errorf("refusedOwner = %v, %v, want what the probe says about the registered server: %v, %v", named, ok, want, wantOK)
	}
}

func TestAnUpdateInProgressPausesEveryStart(t *testing.T) {
	dir := lone(t)
	if Updating() {
		t.Fatal("Updating() with no update lock held")
	}
	release := updateHeld(t)
	if !Updating() {
		t.Fatal("Updating() is false while this process holds the update lock")
	}
	seen := Observe(limited(t), dir)
	if !seen.UpdatePaused || seen.State != StateAbsent {
		t.Fatalf("Observe during an update = %+v, want absent and paused", seen)
	}
	if action, err := Next(seen); err != nil || action != ActWaitUpdate {
		t.Fatalf("Next during an update = %q, %v, want %q", action, err, ActWaitUpdate)
	}
	release()
	if Updating() {
		t.Fatal("Updating() after the update lock was released")
	}
}

func TestAProgramHostingTheFolderIsAttachedTo(t *testing.T) {
	dir := lone(t)
	srv, host := hosting(t, dir)
	seen := Observe(limited(t), dir)
	if seen.State != StateHosted || seen.Reason != "" || !seen.Identity.Embedded || seen.Identity.Address != host.Address() ||
		seen.Identity.Instance != srv.Instance() || seen.Identity.PID != os.Getpid() {
		t.Fatalf("Observe with a hosting program = %+v, want hosted at %s", seen, host.Address())
	}
	if seen.Why == nil || !strings.Contains(seen.Why.Error(), "program process "+strconv.Itoa(os.Getpid())) ||
		!strings.Contains(seen.Why.Error(), host.Address()) {
		t.Fatalf("Why = %v, want the hosting program and its address", seen.Why)
	}
	if action, err := Next(seen); err != nil || action != ActAttach {
		t.Fatalf("Next(hosted) = %q, %v, want %q", action, err, ActAttach)
	}
	host.Leave()
	if seen := Observe(limited(t), dir); seen.State != StateDraining || !seen.Identity.Embedded {
		t.Fatalf("Observe after the host left = %+v, want an embedded host draining", seen)
	}
	host.Close()
	if seen := Observe(limited(t), dir); seen.State != StateAbsent {
		t.Fatalf("Observe after the host closed = %+v, want absent", seen)
	}
}

func TestAStandaloneServerIsReady(t *testing.T) {
	dir := lone(t)
	srv, cfg := serverOf(t, dir)
	if err := cfg.Set(serverconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served, returned := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(returned)
		served <- srv.Serve(ctx)
	}()
	// However the test ends, Serve has returned before it does, so the control channel Serve opened is closed and removed.
	t.Cleanup(func() {
		cancel()
		select {
		case <-returned:
		case <-time.After(awaited):
			t.Errorf("Serve did not return within %s once its context ended", awaited)
		}
	})
	// stopped ends Serve and returns what it returned. It fails the test when Serve has not returned within awaited.
	stopped := func() error {
		t.Helper()
		cancel()
		select {
		case err := <-served:
			return err
		case <-time.After(awaited):
			t.Fatalf("Serve did not return within %s once its context ended", awaited)
			return nil
		}
	}
	// Serve moves the control channel to ready before it closes Listening, so one look after it tells the state.
	select {
	case <-srv.Listening():
	case err := <-served:
		t.Fatalf("Serve returned %v before it listened", err)
	case <-time.After(awaited):
		stopped()
		t.Fatalf("Serve did not listen within %s", awaited)
	}
	seen := Observe(limited(t), dir)
	if seen.State != StateReady || seen.Identity.Embedded || seen.Why != nil || seen.Identity.Instance != srv.Instance() {
		stopped()
		t.Fatalf("Observe with a standalone server = %+v, want ready", seen)
	}
	if action, err := Next(seen); err != nil || action != ActAttach {
		t.Errorf("Next(ready) = %q, %v, want %q", action, err, ActAttach)
	}
	if err := stopped(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if seen := Observe(limited(t), dir); seen.State != StateAbsent {
		t.Fatalf("Observe after the server stopped = %+v, want absent", seen)
	}
}
