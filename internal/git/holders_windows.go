package git

import (
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// environMost caps the bytes read from another process's environment block.
const environMost = 1 << 20

// stillActive is the exit code GetExitCodeProcess reports for a process that is still running.
const stillActive = 259

// Offsets in the 32-bit process environment block and process parameters of a WOW64 process.
const (
	peb32Params   = 0x10
	params32Cwd   = 0x24
	params32Cmd   = 0x40
	params32Env   = 0x48
	params32Size  = 0x290
	params32Bytes = params32Size + 4
)

// workingIn reports whether any git process works in places, reading each git's command line, working folder, and environment
// from its process parameters, so a git elsewhere on the machine never keeps a lock. The second result is false when that cannot
// be known: the process list cannot be read, or a git that is still running cannot be inspected and may be working here.
func workingIn(places []string) (bool, bool) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false, false
	}
	defer windows.CloseHandle(snap)
	self := uint32(os.Getpid())
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	never := neverLocks()
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if entry.ProcessID == self || !program(name) || never[subcommand([]string{name})] {
			continue
		}
		args, cwd, env, err := inspect(entry.ProcessID)
		if err != nil {
			if exited(entry.ProcessID) {
				continue
			}
			return false, false
		}
		if len(args) == 0 {
			args = []string{name}
		}
		if never[subcommand(args)] {
			continue
		}
		if worksIn(args, cwd, env, places) {
			return true, true
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return false, false
	}
	return false, true
}

// exited reports whether process id has ended since the process list was read.
func exited(id uint32) bool {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, id)
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(process)
	var code uint32
	return windows.GetExitCodeProcess(process, &code) == nil && code != stillActive
}

// remote reads size bytes at address in another process.
func remote(process windows.Handle, address, size uintptr) ([]byte, error) {
	if address == 0 || size == 0 {
		return nil, nil
	}
	buf := make([]byte, size)
	var read uintptr
	if err := windows.ReadProcessMemory(process, address, &buf[0], size, &read); err != nil {
		return nil, err
	}
	if read != size {
		return nil, errors.New("short read of another process's memory")
	}
	return buf, nil
}

// utf16Text decodes little-endian UTF-16 bytes, keeping any NUL characters they hold.
func utf16Text(raw []byte) string {
	text := make([]uint16, len(raw)/2)
	for i := range text {
		text[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	return string(utf16.Decode(text))
}

// environOf parses an environment block of NUL-separated UTF-16 KEY=value strings ending at an empty string. Keys are upper-cased
// since Windows compares them without case, and the hidden =C: style entries are skipped.
func environOf(raw []byte) map[string]string {
	env := map[string]string{}
	for pair := range strings.SplitSeq(utf16Text(raw), "\x00") {
		if pair == "" {
			break
		}
		if key, value, ok := strings.Cut(pair, "="); ok && key != "" {
			env[strings.ToUpper(key)] = value
		}
	}
	return env
}

// inspect reads a process's command line, working folder, and environment from its process parameters, using the 32-bit layout
// for a WOW64 process read from a 64-bit one.
func inspect(id uint32) ([]string, string, map[string]string, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, id)
	if err != nil {
		return nil, "", nil, err
	}
	defer windows.CloseHandle(process)
	var target, self bool
	if err := windows.IsWow64Process(process, &target); err != nil {
		return nil, "", nil, err
	}
	if err := windows.IsWow64Process(windows.CurrentProcess(), &self); err != nil {
		return nil, "", nil, err
	}
	var cwdAt, cmdAt, envAt, envSize uintptr
	var cwdLen, cmdLen uint16
	if target && !self {
		var peb32 uintptr
		var size uint32
		if err := windows.NtQueryInformationProcess(process, windows.ProcessWow64Information, unsafe.Pointer(&peb32),
			uint32(unsafe.Sizeof(peb32)), &size); err != nil {
			return nil, "", nil, err
		}
		raw, err := remote(process, peb32+peb32Params, 4)
		if err != nil || len(raw) < 4 {
			return nil, "", nil, errors.New("the 32-bit process environment block could not be read")
		}
		params, err := remote(process, uintptr(binary.LittleEndian.Uint32(raw)), params32Bytes)
		if err != nil || len(params) < params32Bytes {
			return nil, "", nil, errors.New("the 32-bit process parameters could not be read")
		}
		cwdLen, cwdAt = binary.LittleEndian.Uint16(params[params32Cwd:]), uintptr(binary.LittleEndian.Uint32(params[params32Cwd+4:]))
		cmdLen, cmdAt = binary.LittleEndian.Uint16(params[params32Cmd:]), uintptr(binary.LittleEndian.Uint32(params[params32Cmd+4:]))
		envAt, envSize = uintptr(binary.LittleEndian.Uint32(params[params32Env:])), uintptr(binary.LittleEndian.Uint32(params[params32Size:]))
	} else {
		var info windows.PROCESS_BASIC_INFORMATION
		var size uint32
		if err := windows.NtQueryInformationProcess(process, windows.ProcessBasicInformation, unsafe.Pointer(&info),
			uint32(unsafe.Sizeof(info)), &size); err != nil {
			return nil, "", nil, err
		}
		raw, err := remote(process, uintptr(unsafe.Pointer(info.PebBaseAddress))+unsafe.Offsetof(windows.PEB{}.ProcessParameters),
			unsafe.Sizeof(uintptr(0)))
		if err != nil || len(raw) < int(unsafe.Sizeof(uintptr(0))) {
			return nil, "", nil, errors.New("the process environment block could not be read")
		}
		var params windows.RTL_USER_PROCESS_PARAMETERS
		raw, err = remote(process, *(*uintptr)(unsafe.Pointer(&raw[0])), unsafe.Sizeof(params))
		if err != nil || len(raw) < int(unsafe.Sizeof(params)) {
			return nil, "", nil, errors.New("the process parameters could not be read")
		}
		params = *(*windows.RTL_USER_PROCESS_PARAMETERS)(unsafe.Pointer(&raw[0]))
		cwdLen, cwdAt = params.CurrentDirectory.DosPath.Length, uintptr(unsafe.Pointer(params.CurrentDirectory.DosPath.Buffer))
		cmdLen, cmdAt = params.CommandLine.Length, uintptr(unsafe.Pointer(params.CommandLine.Buffer))
		envAt, envSize = uintptr(params.Environment), params.EnvironmentSize
	}
	raw, err := remote(process, cwdAt, uintptr(cwdLen))
	if err != nil {
		return nil, "", nil, err
	}
	cwd := strings.TrimRight(utf16Text(raw), `\`)
	if len(cwd) == 2 && cwd[1] == ':' {
		cwd += `\`
	}
	raw, err = remote(process, cmdAt, uintptr(cmdLen))
	if err != nil {
		return nil, "", nil, err
	}
	args, err := windows.DecomposeCommandLine(utf16Text(raw))
	if err != nil {
		return nil, "", nil, err
	}
	env := map[string]string{}
	if envSize > 0 {
		if raw, err = remote(process, envAt, min(envSize, environMost)&^1); err == nil {
			env = environOf(raw)
		}
	}
	return args, cwd, env, nil
}
