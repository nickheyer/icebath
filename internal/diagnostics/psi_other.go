//go:build !linux

package diagnostics

// stall is unavailable outside Linux and returns nil.
func stall(string) *Stall {
	return nil
}
