//go:build windows

package proc

import (
	"fmt"
	"slices"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Slots of the DXGI methods called, in the order their interfaces lay them out
const (
	dxgiRelease  = 2
	dxgiGetDesc1 = 10
	dxgiEnum1    = 12
)

// Adapter flag of a renderer done in software, such as the Basic Render Driver
const dxgiSoftware = 0x2

// IID of IDXGIFactory1
var dxgiFactory1 = windows.GUID{Data1: 0x770AAE78, Data2: 0xF26F, Data3: 0x4DBA, Data4: [8]byte{0xA8, 0x29, 0x25, 0x3C, 0x83, 0xD1, 0xB3, 0x87}}

// DXGI_ADAPTER_DESC1 as Windows lays it out
type adapterDesc struct {
	Description     [128]uint16
	VendorID        uint32
	DeviceID        uint32
	SubSysID        uint32
	Revision        uint32
	DedicatedVideo  uintptr
	DedicatedSystem uintptr
	SharedSystem    uintptr
	LuidLow         uint32
	LuidHigh        int32
	Flags           uint32
}

// A COM object, by the table of its methods
type comObject struct{ vtbl *[32]uintptr }

// Calls the method in the slot of the object's table, its HRESULT answered
func (o *comObject) call(slot int, args ...uintptr) int32 {
	r, _, _ := syscall.SyscallN(o.vtbl[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return int32(r)
}

// The Display setup class, 4d36e968-e325-11ce-bfc1-08002be10318, which Microsoft says holds the video adapters
var displayClass = windows.GUID{Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}

// Graphics processors of this computer: those DXGI enumerates, each given the version and the maker of its driver from the display class
// of the registry; the registry's alone, without their memory, where DXGI answers nothing, as alpha reads them
func systemGPUs() []GPU {
	listed := displayAdapters(displayRows())
	found := dxgiGPUs()
	if len(found) == 0 {
		return slices.DeleteFunc(listed, func(g GPU) bool { return g.Device == "" })
	}
	for i := range found {
		at := slices.IndexFunc(listed, func(g GPU) bool { return g.Vendor == found[i].Vendor && g.Device == found[i].Device })
		if at >= 0 {
			found[i].Driver, found[i].Module = listed[at].Driver, listed[at].Module
		}
	}
	return found
}

// The display adapters present, at most 16 as alpha reads them, each with the values of its software key Microsoft names
// (MatchingDeviceId, DriverDesc, DriverVersion, ProviderName), the key opened through SetupDiOpenDevRegKey with DIREG_DRV as Microsoft asks
// rather than by its place in the registry, which may change; none when the class can't be listed, an adapter whose key can't be opened
// left out
func displayRows() []displayRow {
	set, err := windows.SetupDiGetClassDevsEx(&displayClass, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil
	}
	defer set.Close()
	var rows []displayRow
	for index := range 16 {
		device, err := set.EnumDeviceInfo(index)
		if err != nil {
			break
		}
		handle, err := set.OpenDevRegKey(device, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DRV, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		key := registry.Key(handle)
		value := func(of string) string {
			text, _, _ := key.GetStringValue(of)
			return text
		}
		rows = append(rows, displayRow{Key: strconv.Itoa(index), Matching: value("MatchingDeviceId"), Description: value("DriverDesc"),
			Version: value("DriverVersion"), Provider: value("ProviderName")})
		key.Close()
	}
	return rows
}

// Graphics processors DXGI enumerates, renderers in software left out: the maker, device, name and memory of each, one with less than
// 512 MB of its own taken as working in the computer's memory and given the share of it Windows lets it use
func dxgiGPUs() []GPU {
	create := windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	if create.Find() != nil {
		return nil
	}
	var factory *comObject
	if r, _, _ := create.Call(uintptr(unsafe.Pointer(&dxgiFactory1)), uintptr(unsafe.Pointer(&factory))); int32(r) != 0 || factory == nil {
		return nil
	}
	defer factory.call(dxgiRelease)
	var found []GPU
	for index := 0; index < 16; index++ {
		var adapter *comObject
		if factory.call(dxgiEnum1, uintptr(index), uintptr(unsafe.Pointer(&adapter))) != 0 || adapter == nil {
			break
		}
		var desc adapterDesc
		ok := adapter.call(dxgiGetDesc1, uintptr(unsafe.Pointer(&desc))) == 0
		adapter.call(dxgiRelease)
		if !ok || desc.Flags&dxgiSoftware != 0 {
			continue
		}
		gpu := GPU{Vendor: Vendor(fmt.Sprintf("%04x", desc.VendorID)), Device: fmt.Sprintf("%04x", desc.DeviceID),
			Name: windows.UTF16ToString(desc.Description[:]), Busy: -1}
		if dedicated := int64(desc.DedicatedVideo); dedicated >= 512<<20 && !n1x(desc.DeviceID<<16|desc.VendorID&0xffff) {
			gpu.Memory, gpu.Free = dedicated, dedicated
		} else {
			gpu.Shared, gpu.Memory, gpu.Free = true, int64(desc.SharedSystem), int64(desc.SharedSystem)
			if memory, ok := ReadMemory(); ok {
				gpu.Free = min(gpu.Memory, memory.Available)
			}
		}
		found = append(found, gpu)
	}
	return found
}
