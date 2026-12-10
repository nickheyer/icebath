//go:build !linux && !windows && !darwin && !freebsd && !dragonfly

package proc

// readBattery reports no battery on unsupported platforms.
func readBattery() (Battery, bool) {
	return Battery{}, false
}
