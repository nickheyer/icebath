//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var powerStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemPowerStatus")

// powerReport mirrors the Windows SYSTEM_POWER_STATUS struct.
type powerReport struct {
	line, flag, percent, saver uint8
	lifetime, full             uint32
}

// readBattery queries Windows GetSystemPowerStatus for battery status.
func readBattery() (Battery, bool) {
	if powerStatus.Find() != nil {
		return Battery{}, false
	}
	var report powerReport
	if done, _, _ := powerStatus.Call(uintptr(unsafe.Pointer(&report))); done == 0 {
		return Battery{}, false
	}
	return systemPower(report.line, report.flag, report.percent, report.saver, report.lifetime)
}
