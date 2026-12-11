//go:build !linux && !darwin

package diagnostics

// loadavg is unread on this system and returns nil.
func loadavg() *float64 {
	return nil
}
