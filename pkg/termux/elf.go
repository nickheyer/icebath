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

// What an ELF file asks of Android's dynamic linker: the libraries it needs, its own name as a library, the folders it names to look for
// libraries in (DT_RUNPATH, else DT_RPATH), and the processor it is built for
type Object struct {
	Needed  []string
	Soname  string
	Runpath []string
	Machine elf.Machine
}

// Processor of each of Termux's architectures, as ELF names it
var machines = map[string]elf.Machine{"aarch64": elf.EM_AARCH64, "arm": elf.EM_ARM, "x86_64": elf.EM_X86_64, "i686": elf.EM_386}

// Processor of an architecture of Termux, false for one Termux builds nothing for
func Machine(arch string) (elf.Machine, bool) {
	m, ok := machines[arch]
	return m, ok
}

// What an ELF file asks, false for a file that is no ELF file
func ReadObject(r io.ReaderAt) (Object, bool, error) {
	magic := make([]byte, 4)
	if n, _ := r.ReadAt(magic, 0); n < 4 || !bytes.Equal(magic, []byte(elf.ELFMAG)) {
		return Object{}, false, nil
	}
	f, err := elf.NewFile(r)
	if err != nil {
		return Object{}, true, fmt.Errorf("An ELF file does not read: %w", err)
	}
	o := Object{Machine: f.Machine}
	if o.Needed, err = f.ImportedLibraries(); err != nil {
		return Object{}, true, fmt.Errorf("The libraries an ELF file needs do not read: %w", err)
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

// The text Android's linker reads as the folder of the ELF file itself in a library path (from API level 24, Termux's floor)
const Origin = "${ORIGIN}"

// Library path of an ELF file at a path under the prefix that leads from its own folder to the prefix's lib folder: ${ORIGIN}/../lib for
// bin/python3, ${ORIGIN} for lib/libz.so.1, ${ORIGIN}/../.. for lib/python3.14/lib-dynload/zlib.so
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

// The bytes of an ELF file with every library path it names (DT_RUNPATH and DT_RPATH) rewritten in place to runpath, the rest of the old
// text's room filled with zeros; false when it names none. Refused when the new path is longer than the old, or when another name of the
// file is read from within the old path, as rewriting it would change that name too
func Relocate(data []byte, runpath string) ([]byte, bool, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, false, fmt.Errorf("An ELF file does not read: %w", err)
	}
	dynamic := f.SectionByType(elf.SHT_DYNAMIC)
	if dynamic == nil || int(dynamic.Link) >= len(f.Sections) {
		return data, false, nil
	}
	strtab := f.Sections[dynamic.Link]
	if strtab.Type != elf.SHT_STRTAB || strtab.Offset+strtab.FileSize > uint64(len(data)) {
		return nil, false, errors.New("The string table of an ELF file's dynamic section is not one, or runs past the file's end.")
	}
	var paths []uint64
	for _, tag := range []elf.DynTag{elf.DT_RUNPATH, elf.DT_RPATH} {
		values, err := f.DynValue(tag)
		if err != nil {
			return nil, false, fmt.Errorf("The library path of an ELF file does not read: %w", err)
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
			return nil, false, errors.New("The library path of an ELF file points past its string table.")
		}
		length := bytes.IndexByte(table[offset:], 0)
		if length < 0 {
			return nil, false, errors.New("The library path of an ELF file has no end.")
		}
		if len(runpath) > length {
			return nil, false, fmt.Errorf("The library path %s is longer than the %d characters the file keeps for it.", runpath, length)
		}
		for _, other := range others {
			if other > offset && other <= offset+uint64(length) {
				return nil, false, errors.New("Another name of the ELF file is read from within its library path, so the path can't be rewritten.")
			}
		}
		room := table[offset : offset+uint64(length)]
		clear(room)
		copy(room, runpath)
	}
	return out, true, nil
}

// Offsets into the dynamic string table that the other strings of the dynamic section and the names of the dynamic symbols are read from
func stringRefs(f *elf.File, dynamic *elf.Section, paths []uint64) ([]uint64, error) {
	var out []uint64
	for _, tag := range []elf.DynTag{elf.DT_NEEDED, elf.DT_SONAME, elf.DT_RUNPATH, elf.DT_RPATH} {
		values, err := f.DynValue(tag)
		if err != nil {
			return nil, fmt.Errorf("The dynamic section of an ELF file does not read: %w", err)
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
		return nil, fmt.Errorf("The dynamic symbols of an ELF file do not read: %w", err)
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
