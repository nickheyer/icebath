//go:build !android || cgo

package httpx

// ConfigureResolver does nothing, since outside Android without cgo the Go resolver finds the system DNS servers itself. The program's
// entry calls it before anything connects.
func ConfigureResolver() {}
