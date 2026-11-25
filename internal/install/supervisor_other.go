//go:build !linux && !darwin && !windows

package install

// Nothing on this system is known to run icebath as a service
func supervisor() Supervisor {
	return Supervisor{}
}
