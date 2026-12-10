//go:build !unix

package portaudio

// quietly invokes call directly on non-Unix platforms.
func quietly(call func()) { call() }
