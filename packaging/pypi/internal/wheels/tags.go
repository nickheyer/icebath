package main

import (
	"debug/elf"
	"debug/macho"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Map GOARCH values to PyPI wheel platform architecture names.
var (
	linuxArchs = map[string]string{"amd64": "x86_64", "arm64": "aarch64", "386": "i686", "arm": "armv7l", "ppc64le": "ppc64le",
		"s390x": "s390x", "riscv64": "riscv64"}
	macArchs    = map[string]string{"amd64": "x86_64", "arm64": "arm64"}
	windowsTags = map[string]string{"amd64": "win_amd64", "arm64": "win_arm64", "386": "win32"}
	androidABIs = map[string]string{"arm64": "arm64_v8a", "arm": "armeabi_v7a", "amd64": "x86_64", "386": "x86"}
)

// Architectures eligible for legacy manylinux2014 tags and supported macOS major versions.
var (
	legacyLinux = []string{"x86_64", "i686", "aarch64", "armv7l", "ppc64le", "s390x"}
	macosMajors = []int{11, 12, 13, 14, 15, 26, 27}
)

const (
	// Minimum glibc minor version (2.17, first release supporting aarch64).
	glibcFloor = 17
	// Default Android API level when no NDK note is present (Termux minimum).
	androidFloor = 24
	// Mach-O load commands encoding the minimum macOS version.
	loadBuildVersion = 0x32
	loadVersionMin   = 0x24
)

// platformTags inspects the binary at program and returns the matching PyPI wheel platform tags.
func platformTags(program, goos, goarch string) ([]string, error) {
	switch goos {
	case "linux":
		if arch, ok := linuxArchs[goarch]; ok {
			return linuxTags(program, arch)
		}
	case "darwin":
		if arch, ok := macArchs[goarch]; ok {
			return macTags(program, arch)
		}
	case "windows":
		if tag, ok := windowsTags[goarch]; ok {
			return []string{tag}, nil
		}
	case "android":
		if abi, ok := androidABIs[goarch]; ok {
			return androidTags(program, abi)
		}
	}
	return nil, fmt.Errorf("unsupported PyPI platform %s/%s", goos, goarch)
}

// linuxTags returns manylinux/musllinux wheel tags derived from PT_INTERP and imported GLIBC symbol versions.
func linuxTags(program, arch string) ([]string, error) {
	f, err := elf.Open(program)
	if err != nil {
		return nil, fmt.Errorf("open ELF binary %s: %v", program, err)
	}
	defer f.Close()
	loader := ""
	for _, prog := range f.Progs {
		if prog.Type == elf.PT_INTERP {
			data, err := io.ReadAll(prog.Open())
			if err != nil {
				return nil, fmt.Errorf("read ELF interpreter from %s: %v", program, err)
			}
			loader = strings.TrimRight(string(data), "\x00")
		}
	}
	if strings.Contains(loader, "ld-musl") {
		return []string{"musllinux_1_2_" + arch}, nil
	}
	minor := glibcFloor
	symbols, err := f.ImportedSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return nil, fmt.Errorf("read imported ELF symbols from %s: %v", program, err)
	}
	for _, symbol := range symbols {
		version, ok := strings.CutPrefix(symbol.Version, "GLIBC_")
		if !ok {
			continue
		}
		parts := strings.Split(version, ".")
		if len(parts) < 2 || parts[0] != "2" {
			continue
		}
		if n, err := strconv.Atoi(parts[1]); err == nil && n > minor {
			minor = n
		}
	}
	tags := []string{fmt.Sprintf("manylinux_2_%d_%s", minor, arch)}
	if minor == glibcFloor && slices.Contains(legacyLinux, arch) {
		tags = append(tags, "manylinux2014_"+arch)
	}
	if loader == "" {
		tags = append(tags, "musllinux_1_1_"+arch)
	}
	return tags, nil
}

// macTags returns the macosx wheel tag from Mach-O minimum version load commands (clamped to 11.0 on arm64).
func macTags(program, arch string) ([]string, error) {
	f, err := macho.Open(program)
	if err != nil {
		return nil, fmt.Errorf("open Mach-O binary %s: %v", program, err)
	}
	defer f.Close()
	var oldest uint32
	for _, load := range f.Loads {
		raw := load.Raw()
		if len(raw) < 16 {
			continue
		}
		switch f.ByteOrder.Uint32(raw[0:4]) {
		case loadBuildVersion:
			oldest = f.ByteOrder.Uint32(raw[12:16])
		case loadVersionMin:
			oldest = f.ByteOrder.Uint32(raw[8:12])
		}
	}
	if oldest == 0 {
		return nil, fmt.Errorf("%s has no minimum macOS version load command", program)
	}
	major, minor := int(oldest>>16), int(oldest>>8&0xff)
	if arch == "arm64" && major < 11 {
		major, minor = 11, 0
	}
	if !slices.Contains(macosMajors, major) {
		return nil, fmt.Errorf("%s targets unsupported macOS %d.%d for PyPI wheel tags", program, major, minor)
	}
	return []string{fmt.Sprintf("macosx_%d_%d_%s", major, minor, arch)}, nil
}

// androidTags returns the android wheel tag from the ELF .note.android.ident section, defaulting to androidFloor.
func androidTags(program, abi string) ([]string, error) {
	f, err := elf.Open(program)
	if err != nil {
		return nil, fmt.Errorf("open ELF binary %s: %v", program, err)
	}
	defer f.Close()
	api := androidFloor
	if section := f.Section(".note.android.ident"); section != nil {
		data, err := section.Data()
		if err != nil {
			return nil, fmt.Errorf("read .note.android.ident from %s: %v", program, err)
		}
		// ELF note layout: namesz (4B), descsz (4B), type (4B), 4-byte-aligned name, then int32 API level.
		if len(data) >= 12 {
			names := int(f.ByteOrder.Uint32(data[0:4]))
			at := 12 + (names+3)&^3
			if len(data) >= at+4 {
				api = int(int32(f.ByteOrder.Uint32(data[at : at+4])))
			}
		}
	}
	return []string{fmt.Sprintf("android_%d_%s", api, abi)}, nil
}
