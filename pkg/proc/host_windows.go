//go:build windows

package proc

import (
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// cpuKey is the registry key describing the first processor.
const cpuKey = `HARDWARE\DESCRIPTION\System\CentralProcessor\0`

var (
	kernel32Host           = windows.NewLazySystemDLL("kernel32.dll")
	isWow64Process2        = kernel32Host.NewProc("IsWow64Process2")
	getUserDefaultLocale   = kernel32Host.NewProc("GetUserDefaultLocaleName")
	getProcessWindowStatus = windows.NewLazySystemDLL("user32.dll").NewProc("GetProcessWindowStation")
)

// machineString reads a string value under HKEY_LOCAL_MACHINE, or "".
func machineString(path, name string) string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	value, _, err := key.GetStringValue(name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// nativeArch returns IsWow64Process2's native machine, else the machine architecture the registry records.
func nativeArch(process string) string {
	var native uint16
	if isWow64Process2.Find() == nil {
		var running uint16
		if ok, _, _ := isWow64Process2.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&running)),
			uintptr(unsafe.Pointer(&native))); ok == 0 {
			native = 0
		}
	}
	machine := machineString(`SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, "PROCESSOR_ARCHITECTURE")
	if arch := windowsNativeArch(native, machine); arch != "unknown" {
		return arch
	}
	return process
}

// hostCPU reads the processor name and vendor from the registry. The vendor is the SoC vendor on arm64, such as NVIDIA on an N1X.
func hostCPU(string) (string, string) {
	return machineString(cpuKey, "ProcessorNameString"), machineString(cpuKey, "VendorIdentifier")
}

// hostRAM reads the physical memory total from GlobalMemoryStatusEx.
func hostRAM() int64 {
	memory, _ := ReadMemory()
	return memory.Total
}

// gpuClass classifies the display adapters the Display device class lists.
func gpuClass(string) string {
	rows, ok := displayRowsRead()
	if !ok {
		return GPUUnknown
	}
	var vendors []string
	for _, row := range rows {
		upper := strings.ToUpper(row.Matching)
		switch {
		case strings.Contains(upper, "VEN_"):
			vendors = append(vendors, hexAfter(upper, "VEN_"))
		case row.Matching == "" && digits(row.Key):
			vendors = append(vendors, "")
		}
	}
	return classifyGPUVendors(vendors)
}

// nvidiaGPUList names the NVIDIA display adapters.
func nvidiaGPUList() []NvidiaGPU {
	return nvidiaFromAdapters(displayAdapters(displayRows()))
}

// osRelease returns the Windows release people name: 11 from build 22000, else the major version.
func osRelease() string {
	v := windows.RtlGetVersion()
	switch {
	case v.MajorVersion == 10 && v.BuildNumber >= 22000:
		return "11"
	case v.MajorVersion == 6 && v.MinorVersion == 3:
		return "8.1"
	case v.MajorVersion == 6 && v.MinorVersion == 2:
		return "8"
	case v.MajorVersion == 6 && v.MinorVersion == 1:
		return "7"
	}
	return strconv.Itoa(int(v.MajorVersion))
}

// osLocale returns the account's first preferred UI language, else its default locale name.
func osLocale() string {
	if languages, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME); err == nil && len(languages) > 0 && languages[0] != "" {
		return languages[0]
	}
	if getUserDefaultLocale.Find() != nil {
		return ""
	}
	buf := make([]uint16, 85)
	if n, _, _ := getUserDefaultLocale.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); n == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// windowsSession returns this process's session ID.
func windowsSession() (uint32, bool) {
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil {
		return 0, false
	}
	return session, true
}

// interactive reports whether this process runs in a user session that is the active console or owns a window station.
func interactive() bool {
	session, ok := windowsSession()
	if !ok || session == 0 {
		return false
	}
	if active := windows.WTSGetActiveConsoleSessionId(); active != 0xFFFFFFFF && active == session {
		return true
	}
	if getProcessWindowStatus.Find() != nil {
		return false
	}
	station, _, _ := getProcessWindowStatus.Call()
	return station != 0
}

// inWSL is false off Linux.
func inWSL() bool {
	return false
}
