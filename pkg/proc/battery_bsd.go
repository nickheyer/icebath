//go:build freebsd || dragonfly

package proc

import "golang.org/x/sys/unix"

// readBattery queries FreeBSD/DragonFly ACPI sysctls for aggregate battery status.
func readBattery() (Battery, bool) {
	value := func(name string) int {
		n, err := unix.SysctlUint32(name)
		if err != nil {
			return -1
		}
		return int(int32(n))
	}
	return acpiBattery(value("hw.acpi.battery.life"), value("hw.acpi.battery.time"), value("hw.acpi.battery.state"),
		value("hw.acpi.battery.units"), value("hw.acpi.acline"))
}
