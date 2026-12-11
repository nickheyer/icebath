//go:build !linux && !darwin && !windows

package proc

// nativeArch returns the process architecture where no emulation probe exists.
func nativeArch(process string) string {
	return process
}

// hostCPU reports no CPU facts where no probe exists.
func hostCPU(string) (string, string) {
	return "", ""
}

// hostRAM returns the memory total this OS reports, or 0.
func hostRAM() int64 {
	memory, _ := ReadMemory()
	return memory.Total
}

// gpuClass reports unknown where no display device probe exists.
func gpuClass(string) string {
	return GPUUnknown
}

// nvidiaGPUList is empty where no NVIDIA driver probe exists.
func nvidiaGPUList() []NvidiaGPU {
	return nil
}

// osRelease is empty where no release probe exists.
func osRelease() string {
	return ""
}

// osLocale is empty where no locale probe exists.
func osLocale() string {
	return ""
}

// windowsSession reports no session off Windows.
func windowsSession() (uint32, bool) {
	return 0, false
}

// interactive is true where no session probe exists.
func interactive() bool {
	return true
}

// inWSL is false off Linux.
func inWSL() bool {
	return false
}
