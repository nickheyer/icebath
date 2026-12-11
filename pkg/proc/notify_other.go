//go:build !linux

package proc

// notify sends nothing off Linux, where no service manager speaks the sd_notify protocol.
func notify(string, string) bool {
	return false
}
