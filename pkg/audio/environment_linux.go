package audio

import (
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// wslKernel reports whether the kernel is the WSL kernel, read once.
var wslKernel = sync.OnceValue(func() bool {
	data, err := os.ReadFile("/proc/version")
	return err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft")
})

// wsl reports whether this process runs in WSL.
func wsl() bool {
	return os.Getenv("WSL_DISTRO_NAME") != "" || wslKernel()
}

// wslPowershell reports whether WSL can play speech through PowerShell and ffmpeg without PulseAudio.
func wslPowershell() bool {
	if !wsl() {
		return false
	}
	_, ps := found("powershell.exe")
	_, ff := found("ffmpeg")
	return ps && ff
}

// pulseSockets returns the PulseAudio and PipeWire socket paths the environment points at.
func pulseSockets() []string {
	var out []string
	for part := range strings.SplitSeq(os.Getenv("PULSE_SERVER"), ";") {
		if p := strings.TrimSpace(part); strings.HasPrefix(p, "unix:") {
			out = append(out, strings.TrimPrefix(p, "unix:"))
		}
	}
	if dir := os.Getenv("PULSE_RUNTIME_PATH"); dir != "" {
		out = append(out, filepath.Join(dir, "native"))
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		out = append(out, filepath.Join(xdg, "pulse", "native"), filepath.Join(xdg, "pipewire-0"))
	}
	return out
}

// soundServer reports whether one of the sound server sockets accepts a connection.
func soundServer() bool {
	for _, path := range pulseSockets() {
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

// portaudioFix tells how to install PortAudio on Linux.
func portaudioFix() string {
	return "Install it with sudo apt-get install libportaudio2."
}
