//go:build !linux && !windows && !darwin && !freebsd && !dragonfly

package proc

// The battery, which this system does not tell of: none
func readBattery() (Battery, bool) {
	return Battery{}, false
}
