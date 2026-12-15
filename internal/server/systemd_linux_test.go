package server

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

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
