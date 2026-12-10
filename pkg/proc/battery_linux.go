//go:build linux

package proc

// readBattery reads internal batteries from sysfs power_supply and checks the ACPI low-power platform profile.
func readBattery() (Battery, bool) {
	b, ok := powerSupplies("/sys/class/power_supply")
	b.Saver = profileSaves(fileText("/sys/firmware/acpi/platform_profile"))
	return b, ok
}
