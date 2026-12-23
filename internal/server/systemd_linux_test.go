package server

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
)

// TestAnEmbeddedServerTellsNoServiceManager verifies that a server Embed marked serves on the address it was given and sends nothing to
// the notify socket of the service manager its program runs under: not the start time Boot asks for, not readiness, not its stop.
func TestAnEmbeddedServerTellsNoServiceManager(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	srv, _ := serving(t)
	// The server closes after Serve returned, which backgrounded waits for as the test ends.
	t.Cleanup(func() { srv.Close() })
	path := filepath.Join(t.TempDir(), "notify")
	socket, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	// The startup watchdog is on, so a server that is not embedded asks the service manager for more start time as Boot runs.
	t.Setenv("ICEBATH_STARTUP_WATCHDOG", "1")
	t.Setenv("WATCHDOG_PID", "")
	t.Setenv("WATCHDOG_USEC", "120000000")
	srv.Embed("127.0.0.1:0")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv.Boot(ctx)
	served := backgrounded(ctx, t, srv, cancel)
	var at string
	for deadline := time.Now().Add(5 * time.Second); at == ""; time.Sleep(10 * time.Millisecond) {
		at, _ = srv.Serving()
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for Serve to bind its listener")
		}
	}
	if host, _, err := net.SplitHostPort(at); err != nil || host != "127.0.0.1" {
		t.Fatalf("Serve listens at %q, want the loopback address Embed named", at)
	}
	buf := make([]byte, 1024)
	if err := socket.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := socket.Read(buf); err == nil {
		t.Fatalf("the embedded server sent %q to the notify socket while serving", buf[:n])
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if err := socket.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := socket.Read(buf); err == nil {
		t.Fatalf("the embedded server sent %q to the notify socket as it stopped", buf[:n])
	}
}

func TestReadinessDisablesUnfedWatchdog(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	srv, cfg := serving(t)
	defer srv.Close()
	if err := cfg.Set(serverconfig.ServiceWatchdog, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "notify")
	socket, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	t.Setenv("WATCHDOG_PID", "")
	t.Setenv("WATCHDOG_USEC", "120000000")
	srv.notifyReady(t.Context(), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7433})
	if err := socket.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	n, err := socket.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if msg := string(buf[:n]); !strings.HasPrefix(msg, "READY=1\n") || !strings.Contains(msg, "\nWATCHDOG_USEC=0") {
		t.Fatalf("unexpected readiness notification %q", msg)
	}
}
