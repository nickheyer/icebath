package audio

import (
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// wsl reports whether this process runs in WSL, which a Mac never does.
func wsl() bool { return false }

// wslPowershell reports whether WSL can play speech through PowerShell, which a Mac never does.
func wslPowershell() bool { return false }

// soundServer reports whether a PulseAudio server the environment points at accepts a connection.
func soundServer() bool {
	var sockets []string
	for part := range strings.SplitSeq(os.Getenv("PULSE_SERVER"), ";") {
		if p := strings.TrimSpace(part); strings.HasPrefix(p, "unix:") {
			sockets = append(sockets, strings.TrimPrefix(p, "unix:"))
		}
	}
	if dir := os.Getenv("PULSE_RUNTIME_PATH"); dir != "" {
		sockets = append(sockets, filepath.Join(dir, "native"))
	}
	for _, path := range sockets {
		if info, err := os.Stat(path); err != nil || info.Mode()&fs.ModeSocket == 0 {
			continue
		}
		if conn, err := httpx.Dialing(&net.Dialer{Timeout: 500 * time.Millisecond})(context.Background(), "unix", path); err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// portaudioFix tells how to install PortAudio on a Mac.
func portaudioFix() string {
	return "Install it with brew install portaudio."
}
