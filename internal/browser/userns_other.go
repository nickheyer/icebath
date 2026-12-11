//go:build !linux

package browser

// usernsProbe reports no refusal: user namespaces gate Chromium's sandbox on Linux only.
func usernsProbe() (blocked, standing bool) { return false, true }
