package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"golang.org/x/net/http2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

type testOfferer struct {
	features []string
}

func (testOfferer) Mount(*connect.Server) {}

func (o testOfferer) Offers() Offers {
	return Offers{Features: o.features}
}

func readMaxConcurrentStreams(t *testing.T, addr string) uint32 {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatalf("write HTTP/2 preface: %v", err)
	}
	framer := http2.NewFramer(conn, conn)
	if err := framer.WriteSettings(); err != nil {
		t.Fatalf("write client SETTINGS: %v", err)
	}
	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			t.Fatalf("read HTTP/2 frame: %v", err)
		}
		sf, ok := frame.(*http2.SettingsFrame)
		if !ok || sf.IsAck() {
			continue
		}
		val, found := sf.Value(http2.SettingMaxConcurrentStreams)
		if !found {
			t.Fatalf("server SETTINGS frame omitted SETTINGS_MAX_CONCURRENT_STREAMS")
		}
		return val
	}
}

func TestTheServerTakesMoreStreamsThanAWindowOpens(t *testing.T) {
	t.Run("Host", func(t *testing.T) {
		srv, _ := serving(t)
		host, err := srv.Host(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer host.Close()
		if got := readMaxConcurrentStreams(t, host.Address()); got != streamsMost {
			t.Fatalf("Host SETTINGS_MAX_CONCURRENT_STREAMS = %d, want %d", got, streamsMost)
		}
	})

	t.Run("Serve", func(t *testing.T) {
		srv, cfg := serving(t)
		if err := cfg.Set(serverconfig.Address, "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		served := make(chan error, 1)
		go func() {
			served <- srv.Serve(ctx)
		}()
		var addr string
		for deadline := time.Now().Add(5 * time.Second); addr == ""; time.Sleep(10 * time.Millisecond) {
			addr, _ = srv.Serving()
			if time.Now().After(deadline) {
				cancel()
				t.Fatal("timed out waiting for Serve to bind listener")
			}
		}
		if got := readMaxConcurrentStreams(t, addr); got != streamsMost {
			cancel()
			t.Fatalf("Serve SETTINGS_MAX_CONCURRENT_STREAMS = %d, want %d", got, streamsMost)
		}
		cancel()
		if err := <-served; err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	})
}

func isolatedSettingsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	if err := os.MkdirAll(filepath.Join(dir, "profiles", "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// hostSubprocess runs a hosting window in a child process so the parent test process is not a
// descendant of the host (which would classify it as an agent-spawned process).
type hostSubprocess struct {
	cmd      *exec.Cmd
	stdout   *bytes.Buffer
	stderr   *bytes.Buffer
	scanDone chan struct{}
	waited   bool
}

func startHostSubprocess(t *testing.T, mode, dir string, expectFeatures []string) *hostSubprocess {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestYieldHelper$", "-test.v")
	cmd.Env = append(os.Environ(),
		"ICEBATH_TEST_YIELD_MODE="+mode,
		"ICEBATH_TEST_YIELD_DIR="+dir,
		"ICEBATH_TEST_EXPECT_PID="+strconv.Itoa(os.Getpid()),
		"ICEBATH_TEST_EXPECT_FEATURES="+strings.Join(expectFeatures, ","),
	)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		signaled := false
		scanner := bufio.NewScanner(pipe)
		for scanner.Scan() {
			line := scanner.Text()
			stdout.WriteString(line)
			stdout.WriteByte('\n')
			if !signaled && strings.TrimSpace(line) == "HOST_READY" {
				signaled = true
				close(ready)
			}
		}
	}()
	sub := &hostSubprocess{cmd: cmd, stdout: &stdout, stderr: &stderr, scanDone: scanDone}
	t.Cleanup(func() {
		if !sub.waited {
			_ = sub.cmd.Process.Kill()
			<-sub.scanDone
			_ = sub.cmd.Wait()
			sub.waited = true
		}
	})
	select {
	case <-ready:
		return sub
	case <-scanDone:
		err := sub.cmd.Wait()
		sub.waited = true
		t.Fatalf("host subprocess (%s) exited before HOST_READY (err=%v)\nstdout:\n%s\nstderr:\n%s",
			mode, err, stdout.String(), stderr.String())
		return nil
	case <-time.After(15 * time.Second):
		_ = sub.cmd.Process.Kill()
		<-sub.scanDone
		_ = sub.cmd.Wait()
		sub.waited = true
		t.Fatalf("timed out waiting for host subprocess (%s) HOST_READY\nstdout:\n%s\nstderr:\n%s",
			mode, stdout.String(), stderr.String())
		return nil
	}
}

func (s *hostSubprocess) wait(t *testing.T) {
	t.Helper()
	<-s.scanDone
	err := s.cmd.Wait()
	s.waited = true
	if err != nil {
		t.Fatalf("host subprocess failed: %v\nstdout:\n%s\nstderr:\n%s", err, s.stdout.String(), s.stderr.String())
	}
}

func TestYieldHelper(t *testing.T) {
	mode := os.Getenv("ICEBATH_TEST_YIELD_MODE")
	if mode == "" {
		return
	}
	dir := os.Getenv("ICEBATH_TEST_YIELD_DIR")
	expectPID, _ := strconv.Atoi(os.Getenv("ICEBATH_TEST_EXPECT_PID"))
	var expectFeatures []string
	if raw := os.Getenv("ICEBATH_TEST_EXPECT_FEATURES"); raw != "" {
		expectFeatures = strings.Split(raw, ",")
	}

	cfg := config.New(dir)
	defer cfg.Close()
	srv := New(cfg)
	defer srv.Close()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	host, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()

	if got := host.Successor(); got != 0 {
		t.Fatalf("Successor() before yield = %d, want 0", got)
	}

	// Same-process VerbYield is refused and leaves Yielded open.
	const refusal = "Only an icebath server for this settings folder can take it over from the hosting window."
	if err := Query(t.Context(), dir, VerbYield, map[string]any{"features": []string{"sessions_only"}}, nil); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("self VerbYield err = %v, want %q", err, refusal)
	}
	select {
	case <-host.Yielded():
		t.Fatal("Yielded closed after refused self yield")
	default:
	}

	fmt.Println("HOST_READY")

	select {
	case <-host.Yielded():
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Yielded")
	}

	if srv.Hosting() != nil {
		t.Fatal("srv.Hosting() != nil after yield")
	}
	if got := host.Successor(); got != expectPID {
		t.Fatalf("Successor() = %d, want %d", got, expectPID)
	}
	for _, feature := range expectFeatures {
		if !host.SuccessorOffers(feature) {
			t.Errorf("SuccessorOffers(%q) = false, want true", feature)
		}
	}
	if host.SuccessorOffers("unoffered_feature") {
		t.Error("SuccessorOffers(\"unoffered_feature\") = true, want false")
	}

	if mode == "yield" {
		// A second yield does not overwrite the recorded PID or features.
		host.yield([]string{"unoffered_feature"}, expectPID+999)
		if got := host.Successor(); got != expectPID {
			t.Fatalf("second yield overwrote Successor() to %d, want %d", got, expectPID)
		}
		for _, feature := range expectFeatures {
			if !host.SuccessorOffers(feature) {
				t.Errorf("second yield dropped feature %q", feature)
			}
		}
		if host.SuccessorOffers("unoffered_feature") {
			t.Error("second yield added unoffered_feature")
		}
	}
}

func TestYieldOverTheControlChannelCarriesTheServersFeatures(t *testing.T) {
	dir := isolatedSettingsDir(t)
	sub := startHostSubprocess(t, "yield", dir, []string{"sessions_only"})

	// An unregistered peer process is refused and leaves the host publishing.
	const refusal = "Only an icebath server for this settings folder can take it over from the hosting window."
	if err := Query(t.Context(), dir, VerbYield, map[string]any{"features": []string{"sessions_only"}}, nil); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("unregistered VerbYield err = %v, want %q", err, refusal)
	}
	var still Identity
	if err := Query(t.Context(), dir, VerbIdentify, nil, &still); err != nil || !still.Window || still.State != StateReady {
		t.Fatalf("after refused VerbYield, identify = (%+v, %v), want ready window host", still, err)
	}

	// Registering as an icebath server of this folder lets VerbYield succeed and carry features + PID.
	presence, err := install.Present(install.Announce{Purpose: install.Server, Settings: dir}, nil, nil)
	if err != nil {
		t.Fatalf("install.Present: %v", err)
	}
	defer presence.Close()

	// Malformed yield parameters with unknown keys are refused with a plain sentence and leave the host publishing.
	const badYield = "The hand-over request may include only a list of features."
	if err := Query(t.Context(), dir, VerbYield, map[string]any{"features": []string{"sessions_only"}, "extra": true}, nil); err == nil ||
		err.Error() != badYield {
		t.Fatalf("malformed VerbYield err = %v, want %q", err, badYield)
	}
	if err := Query(t.Context(), dir, VerbIdentify, nil, &still); err != nil || !still.Window || still.State != StateReady {
		t.Fatalf("after malformed VerbYield, identify = (%+v, %v), want ready window host", still, err)
	}

	if err := Query(t.Context(), dir, VerbYield, map[string]any{"features": []string{"sessions_only"}}, nil); err != nil {
		t.Fatalf("registered VerbYield failed: %v", err)
	}
	sub.wait(t)
}

func TestTakeOverSendsWhatTheServerOffers(t *testing.T) {
	dir := isolatedSettingsDir(t)

	cfg := config.New(dir)
	defer cfg.Close()
	srv := New(cfg)
	defer srv.Close()
	srv.Register(testOfferer{features: []string{"alpha_feature", "sessions_only"}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	offered := srv.offered().Features
	if len(offered) == 0 {
		t.Fatal("srv.offered().Features is empty")
	}
	sub := startHostSubprocess(t, "takeover", dir, offered)

	presence, err := install.Present(install.Announce{Purpose: install.Server, Settings: dir}, nil, nil)
	if err != nil {
		t.Fatalf("install.Present: %v", err)
	}
	defer presence.Close()

	stop, err := srv.startControl(t.Context())
	if errors.Is(err, ErrControlConflict) {
		stop, err = srv.takeOver(t.Context())
	}
	if err != nil {
		t.Fatalf("takeOver failed: %v", err)
	}
	defer stop()

	sub.wait(t)
}
