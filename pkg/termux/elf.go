package termux

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Object contains ELF metadata relevant to Android's dynamic linker: needed libraries, soname, runpath, and CPU architecture.
type Object struct {
	Needed  []string
	Soname  string
	Runpath []string
	Machine elf.Machine
}

// machines maps Termux architecture names to ELF machine constants.
var machines = map[string]elf.Machine{"aarch64": elf.EM_AARCH64, "arm": elf.EM_ARM, "x86_64": elf.EM_X86_64, "i686": elf.EM_386}

// Machine returns the ELF machine type for a Termux architecture, or false if unsupported.
func Machine(arch string) (elf.Machine, bool) {
	m, ok := machines[arch]
	return m, ok
}

// ReadObject inspects r and returns its ELF metadata, reporting false if the input is not an ELF file.
func ReadObject(r io.ReaderAt) (Object, bool, error) {
	magic := make([]byte, 4)
	if n, _ := r.ReadAt(magic, 0); n < 4 || !bytes.Equal(magic, []byte(elf.ELFMAG)) {
		return Object{}, false, nil
	}
	f, err := elf.NewFile(r)
	if err != nil {
		return Object{}, true, fmt.Errorf("unreadable ELF file: %w", err)
	}
	o := Object{Machine: f.Machine}
	if o.Needed, err = f.ImportedLibraries(); err != nil {
		return Object{}, true, fmt.Errorf("unreadable ELF needed libraries: %w", err)
	}
	if names, _ := f.DynString(elf.DT_SONAME); len(names) > 0 {
		o.Soname = names[0]
	}
	paths, _ := f.DynString(elf.DT_RUNPATH)
	if len(paths) == 0 {
		paths, _ = f.DynString(elf.DT_RPATH)
	}
	for _, path := range paths {
		for _, folder := range strings.Split(path, ":") {
			if folder != "" {
				o.Runpath = append(o.Runpath, folder)
			}
		}
	}
	return o, true, nil
}

// Origin is the dynamic linker token expanded to the ELF binary's directory (supported since Android API 24).
const Origin = "${ORIGIN}"

// OriginPath computes the relative RPATH from a prefix-relative ELF path to the prefix's lib directory
// (for example, ${ORIGIN}/../lib for bin/python3 or ${ORIGIN} for lib/libz.so.1).
func OriginPath(path string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	dir := segments[:len(segments)-1]
	common := 0
	if len(dir) > 0 && dir[0] == "lib" {
		common = 1
	}
	parts := []string{Origin}
	for range dir[common:] {
		parts = append(parts, "..")
	}
	if common == 0 {
		parts = append(parts, "lib")
	}
	return strings.Join(parts, "/")
}

// Relocate rewrites DT_RUNPATH and DT_RPATH entries in data to runpath in place, zero-padding any remaining bytes.
// It returns false if no runpath entries exist, and refuses if runpath is too long or overlaps another string-table reference.
func Relocate(data []byte, runpath string) ([]byte, bool, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, false, fmt.Errorf("unreadable ELF file: %w", err)
	}
	dynamic := f.SectionByType(elf.SHT_DYNAMIC)
	if dynamic == nil || int(dynamic.Link) >= len(f.Sections) {
		return data, false, nil
	}
	strtab := f.Sections[dynamic.Link]
	if strtab.Type != elf.SHT_STRTAB || strtab.Offset > uint64(len(data)) || strtab.FileSize > uint64(len(data))-strtab.Offset {
		return nil, false, errors.New("ELF dynamic string table is missing or truncated")
	}
	var paths []uint64
	for _, tag := range []elf.DynTag{elf.DT_RUNPATH, elf.DT_RPATH} {
		values, err := f.DynValue(tag)
		if err != nil {
			return nil, false, fmt.Errorf("unreadable ELF library path: %w", err)
		}
		paths = append(paths, values...)
	}
	if len(paths) == 0 {
		return data, false, nil
	}
	others, err := stringRefs(f, dynamic, paths)
	if err != nil {
		return nil, false, err
	}
	out := bytes.Clone(data)
	table := out[strtab.Offset : strtab.Offset+strtab.FileSize]
	for _, offset := range paths {
		if offset >= uint64(len(table)) {
			return nil, false, errors.New("ELF library path offset is past the string table")
		}
		length := bytes.IndexByte(table[offset:], 0)
		if length < 0 {
			return nil, false, errors.New("ELF library path is unterminated")
		}
		if len(runpath) > length {
			return nil, false, fmt.Errorf("library path %s exceeds the %d-byte slot in the ELF string table", runpath, length)
		}
		for _, other := range others {
			if other > offset && other <= offset+uint64(length) {
				return nil, false, errors.New("another ELF string shares the library path suffix, so it cannot be safely rewritten")
			}
		}
		room := table[offset : offset+uint64(length)]
		clear(room)
		copy(room, runpath)
	}
	return out, true, nil
}

// stringRefs collects offsets into the dynamic string table referenced by non-runpath entries and dynamic symbols.
func stringRefs(f *elf.File, dynamic *elf.Section, paths []uint64) ([]uint64, error) {
	var out []uint64
	for _, tag := range []elf.DynTag{elf.DT_NEEDED, elf.DT_SONAME, elf.DT_RUNPATH, elf.DT_RPATH} {
		values, err := f.DynValue(tag)
		if err != nil {
			return nil, fmt.Errorf("unreadable ELF dynamic section: %w", err)
		}
		for _, v := range values {
			if !slices.Contains(paths, v) {
				out = append(out, v)
			}
		}
	}
	symbols := f.SectionByType(elf.SHT_DYNSYM)
	if symbols == nil || symbols.Link != dynamic.Link {
		return out, nil
	}
	data, err := symbols.Data()
	if err != nil {
		return nil, fmt.Errorf("unreadable ELF dynamic symbols: %w", err)
	}
	size := 16
	if f.Class == elf.ELFCLASS64 {
		size = 24
	}
	for i := 0; i+size <= len(data); i += size {
		out = append(out, uint64(f.ByteOrder.Uint32(data[i:i+4])))
	}
	return out, nil
}
