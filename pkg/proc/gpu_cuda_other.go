//go:build !windows && !(linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime)

package proc

// The CUDA driver, which this system has none of icebath can load: nothing
func cudaDriver() (string, bool) {
	return "", false
}

// Whether the first NVIDIA processor works in the computer's memory, which no CUDA driver here says
func cudaIntegrated() (bool, bool) {
	return false, false
}
