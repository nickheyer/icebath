//go:build !linux && !darwin && !windows

package audio

// wsl reports whether this process runs in WSL, which it does only on Linux.
func wsl() bool { return false }

// wslPowershell reports whether WSL can play speech through PowerShell, which it can only on Linux.
func wslPowershell() bool { return false }

// soundServer reports whether a PulseAudio or PipeWire server is reachable, which this system is not known to offer.
func soundServer() bool { return false }

// portaudioFix tells how to install PortAudio on this system.
func portaudioFix() string {
	return "Install the PortAudio library with the package manager of this system."
}
