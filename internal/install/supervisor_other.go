//go:build !linux && !darwin && !windows

package install

// supervisor is a stub on platforms without supported service-manager detection.
func supervisor() Supervisor {
	return Supervisor{}
}
