//go:build linux

package proc

// The batteries the kernel's power supplies name, peripherals' left out, and whether the platform profile saves power
func readBattery() (Battery, bool) {
	b, ok := powerSupplies("/sys/class/power_supply")
	b.Saver = profileSaves(fileText("/sys/firmware/acpi/platform_profile"))
	return b, ok
}
