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

// Architectures as the wheel tags of each family name them, by the name Go gives them
var (
	linuxArchs = map[string]string{"amd64": "x86_64", "arm64": "aarch64", "386": "i686", "arm": "armv7l", "ppc64le": "ppc64le",
		"s390x": "s390x", "riscv64": "riscv64"}
	macArchs    = map[string]string{"amd64": "x86_64", "arm64": "arm64"}
	windowsTags = map[string]string{"amd64": "win_amd64", "arm64": "win_arm64", "386": "win32"}
	androidABIs = map[string]string{"arm64": "arm64_v8a", "arm": "armeabi_v7a", "amd64": "x86_64", "386": "x86"}
)

// Architectures the legacy manylinux2014 name was given for, and the majors of macOS PyPI takes wheels of beside 10
var (
	legacyLinux = []string{"x86_64", "i686", "aarch64", "armv7l", "ppc64le", "s390x"}
	macosMajors = []int{11, 12, 13, 14, 15, 26, 27}
)

const (
	// Oldest glibc a manylinux wheel of icebath names, the first that aarch64 has
	glibcFloor = 17
	// Android API level of a program that names none, Termux's floor
	androidFloor = 24
	// Load commands of a Mach-O program that name the oldest macOS it runs on
	loadBuildVersion = 0x32
	loadVersionMin   = 0x24
)

// Platform tags a wheel of the program carries, read from the program file: the newest glibc it asks for on Linux, the oldest macOS it
// runs on, the Android API level it was built for. An error for a program PyPI has no tag for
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
	return nil, fmt.Errorf("PyPI has no platform tag for a program of %s/%s.", goos, goarch)
}

// manylinux of the newest glibc version the program's imported symbols name, 2.17 at least, with the legacy manylinux2014 name beside it at
// 2.17; a program that names no loader runs on musl too
func linuxTags(program, arch string) ([]string, error) {
	f, err := elf.Open(program)
	if err != nil {
		return nil, fmt.Errorf("The program %s is not an ELF file: %v.", program, err)
	}
	defer f.Close()
	loader := ""
	for _, prog := range f.Progs {
		if prog.Type == elf.PT_INTERP {
			data, err := io.ReadAll(prog.Open())
			if err != nil {
				return nil, fmt.Errorf("The loader the program %s names can't be read: %v.", program, err)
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
		return nil, fmt.Errorf("The symbols the program %s imports can't be read: %v.", program, err)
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

// macosx of the oldest macOS the program's load commands name, 11.0 at least on arm64, which macOS ran first
func macTags(program, arch string) ([]string, error) {
	f, err := macho.Open(program)
	if err != nil {
		return nil, fmt.Errorf("The program %s is not a Mach-O file: %v.", program, err)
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
		return nil, fmt.Errorf("The program %s does not declare a minimum macOS version.", program)
	}
	major, minor := int(oldest>>16), int(oldest>>8&0xff)
	if arch == "arm64" && major < 11 {
		major, minor = 11, 0
	}
	if !slices.Contains(macosMajors, major) {
		return nil, fmt.Errorf("The program %s runs on macOS %d.%d and later, which no wheel tag PyPI takes names.", program, major, minor)
	}
	return []string{fmt.Sprintf("macosx_%d_%d_%s", major, minor, arch)}, nil
}

// android of the API level the note of the NDK in the program names, Termux's floor for a program built without one
func androidTags(program, abi string) ([]string, error) {
	f, err := elf.Open(program)
	if err != nil {
		return nil, fmt.Errorf("The program %s is not an ELF file: %v.", program, err)
	}
	defer f.Close()
	api := androidFloor
	if section := f.Section(".note.android.ident"); section != nil {
		data, err := section.Data()
		if err != nil {
			return nil, fmt.Errorf("The Android note in the program %s can't be read: %v.", program, err)
		}
		// The note: the sizes of its name and its description, its type, the name padded to four bytes, then the API level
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
