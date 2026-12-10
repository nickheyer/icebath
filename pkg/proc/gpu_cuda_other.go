//go:build !windows && !(linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime)

package proc

// cudaDriver is unsupported on this platform.
func cudaDriver() (string, bool) {
	return "", false
}

// cudaIntegrated is unsupported on this platform.
func cudaIntegrated() (bool, bool) {
	return false, false
}
