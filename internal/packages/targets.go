package packages

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Supported targets for pinned package archives.
var Targets = []string{
	"win32-x64",
	"win32-arm64",
	"linux-x64",
	"linux-arm64",
	"linux-x64-musl",
	"linux-arm64-musl",
	"linux-arm64-bionic",
	"darwin-x64",
	"darwin-arm64",
}

// Linux targets using musl libc.
var Musl = sync.OnceValue(func() map[string]bool { return map[string]bool{"linux-x64-musl": true, "linux-arm64-musl": true} })

// Termux arm64 target with pre-built Python wheel pins.
const Bionic = "linux-arm64-bionic"

// Gap key matching all Termux targets.
const Android = "android"

// All Termux targets produced by platform detection.
var AndroidTargets = []string{"linux-arm64-bionic", "linux-arm-bionic", "linux-x64-bionic", "linux-x86-bionic"}

// OnAndroid reports whether target is an Android Termux target.
func OnAndroid(target string) bool {
	return strings.HasSuffix(target, "-bionic")
}

// Rust target triples keyed by icebath target.
var RustTriple = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"win32-x64":        "x86_64-pc-windows-msvc",
		"win32-arm64":      "aarch64-pc-windows-msvc",
		"linux-x64":        "x86_64-unknown-linux-gnu",
		"linux-arm64":      "aarch64-unknown-linux-gnu",
		"linux-x64-musl":   "x86_64-unknown-linux-musl",
		"linux-arm64-musl": "aarch64-unknown-linux-musl",
		"darwin-x64":       "x86_64-apple-darwin",
		"darwin-arm64":     "aarch64-apple-darwin",
	}
})

var current = sync.OnceValue(detect)

// CurrentTarget returns the detected platform target for this machine.
func CurrentTarget() string {
	return current()
}

func detect() string {
	arch := "x64"
	switch {
	case nativeArm64():
		arch = "arm64"
	// 32-bit userlands (such as 32-bit Termux). 32-bit Windows processes on 64-bit Windows use x64.
	case runtime.GOARCH == "arm":
		arch = "arm"
	case runtime.GOARCH == "386" && os.Getenv("PROCESSOR_ARCHITEW6432") == "":
		arch = "x86"
	}
	switch runtime.GOOS {
	case "windows":
		return "win32-" + arch
	case "darwin":
		return "darwin-" + arch
	}
	if bionic() {
		return "linux-" + arch + "-bionic"
	}
	if musl() {
		return "linux-" + arch + "-musl"
	}
	return "linux-" + arch
}

// nativeArm64 reports whether the host hardware is arm64, even under x64 emulation.
func nativeArm64() bool {
	return proc.ReadHost().NativeArch == "arm64"
}

// bionic reports whether the host is running under Termux on Android.
func bionic() bool {
	if runtime.GOOS == "android" {
		return true
	}
	if _, known := loaderMusl("/bin/sh"); known {
		return false
	}
	for _, shell := range []string{"/system/bin/sh", "/data/data/com.termux/files/usr/bin/sh"} {
		if head, ok := elfHead(shell); ok && bytes.Contains(head, []byte("/system/bin/linker")) {
			return true
		}
	}
	return false
}

// musl reports whether the host userland uses musl libc.
func musl() bool {
	for _, program := range []string{"/bin/sh", "/bin/ls"} {
		if isMusl, known := loaderMusl(program); known {
			return isMusl
		}
	}
	if exe, err := os.Executable(); err == nil {
		if isMusl, known := loaderMusl(exe); known {
			return isMusl
		}
	}
	matches, _ := filepath.Glob("/lib/ld-musl-*.so.1")
	return len(matches) > 0
}

// elfHead reads up to 8 KiB of path and reports whether it is an ELF binary.
func elfHead(path string) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	head := make([]byte, 8192)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	return head, bytes.HasPrefix(head, []byte("\x7fELF"))
}

// loaderMusl inspects an ELF binary's dynamic linker path to detect musl vs. glibc.
func loaderMusl(path string) (bool, bool) {
	head, ok := elfHead(path)
	switch {
	case !ok:
		return false, false
	case bytes.Contains(head, []byte("ld-musl-")):
		return true, true
	case bytes.Contains(head, []byte("ld-linux")):
		return false, true
	}
	return false, false
}

// archMatches reports whether bin's executable header matches target's CPU architecture.
func archMatches(bin, target string) (bool, bool) {
	parts := strings.Split(target, "-")
	if len(parts) < 2 {
		return false, true
	}
	arch := parts[1]
	f, err := os.Open(bin)
	if err != nil {
		return false, false
	}
	defer f.Close()
	head := make([]byte, 64)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case len(head) >= 64 && string(head[:2]) == "MZ":
		offset := binary.LittleEndian.Uint32(head[60:64])
		sig := make([]byte, 6)
		if m, _ := f.ReadAt(sig, int64(offset)); m < 6 || string(sig[:4]) != "PE\x00\x00" {
			return false, false
		}
		want, ok := map[string]uint16{"x64": 0x8664, "arm64": 0xAA64, "x86": 0x14C, "arm": 0x1C4}[arch]
		return ok && binary.LittleEndian.Uint16(sig[4:6]) == want, true
	case len(head) >= 20 && string(head[:4]) == "\x7fELF":
		want, ok := map[string]uint16{"x64": 0x3E, "arm64": 0xB7, "x86": 0x03, "arm": 0x28}[arch]
		return ok && binary.LittleEndian.Uint16(head[18:20]) == want, true
	case len(head) >= 8 && (string(head[:4]) == "\xcf\xfa\xed\xfe" || string(head[:4]) == "\xfe\xed\xfa\xcf"):
		want, ok := map[string]uint32{"x64": 0x01000007, "arm64": 0x0100000C}[arch]
		return ok && binary.LittleEndian.Uint32(head[4:8]) == want, true
	case len(head) >= 4 && (string(head[:4]) == "\xca\xfe\xba\xbe" || string(head[:4]) == "\xbe\xba\xfe\xca"):
		return true, true
	}
	return false, false
}
