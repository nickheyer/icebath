//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var powerStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemPowerStatus")

// SYSTEM_POWER_STATUS as Windows lays it out for GetSystemPowerStatus to fill
type powerReport struct {
	line, flag, percent, saver uint8
	lifetime, full             uint32
}

// The battery as Windows tells it, none when its flags say the computer has none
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
