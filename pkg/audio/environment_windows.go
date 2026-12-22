package audio

// wsl reports whether this process runs in WSL, which a Windows process never does.
func wsl() bool { return false }

// wslPowershell reports whether WSL can play speech through PowerShell, which a Windows process never needs.
func wslPowershell() bool { return false }

// soundServer reports whether a PulseAudio or PipeWire server is reachable, which Windows reaches through its own sound system instead.
func soundServer() bool { return false }

// portaudioFix tells how to install PortAudio on Windows.
func portaudioFix() string {
	return "Put portaudio.dll in a folder on PATH, or libportaudio64bit.dll next to icebath.exe."
}
