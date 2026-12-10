//go:build darwin

package sqlitex

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// PROC_PIDVNODEPATHINFO constants: two 1176-byte vnode_info_path structs (cwd first), each with path at offset 152.
const (
	foreignFolders     = 9
	foreignFoldersSize = 2352
	foreignCwdAt       = 152
)

// foreignScan inspects open descriptors of other processes via proc_info on macOS.
// It matches files by device/inode or by case-insensitive path on the same device (for unlinked generations).
func foreignScan(path string, suspect func(pid int) bool, stop *atomic.Bool) []Holder {
	var out []Holder
	family := foreignFamily(path)
	named := map[string]bool{}
	watched := map[[2]uint64]bool{}
	var device uint64
	known := false
	for i, name := range family {
		named[strings.ToLower(name)] = true
		dev, ino, err := foreignIdentity(name)
		if err != nil {
			if !foreignGone(err) {
				out = append(out, Holder{Unsure: true, Target: fmt.Sprintf("cannot stat %s: %v", name, err)})
			}
			continue
		}
		// Keep unknown-identity files in named only, without indexing dev/ino.
		if !foreignKnown(dev, ino) {
			continue
		}
		watched[[2]uint64{dev, ino}] = true
		if i == 0 {
			device, known = dev, true
		}
	}
	pids, err := darwinPids()
	if err != nil {
		return append(out, Holder{Unsure: true, Target: fmt.Sprintf("cannot list processes: %v", err)})
	}
	own := os.Getpid()
	record := make([]byte, darwinRecordSize)
	for _, pid := range pids {
		if pid == own {
			continue
		}
		if stop.Load() {
			return out
		}
		fds, err := darwinFDs(pid)
		if err != nil {
			if !foreignGone(err) && suspect(pid) {
				out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("cannot list open files of %s: %v", Describe(pid),
					err)})
			}
			continue
		}
		for _, fd := range fds {
			if stop.Load() {
				return out
			}
			n, err := darwinProcInfo(darwinPidFDInfo, pid, darwinVnodePath, uint64(fd), record)
			if err != nil {
				if !foreignGone(err) && suspect(pid) {
					out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("cannot inspect open file %d of %s: %v", fd,
						Describe(pid), err)})
				}
				continue
			}
			if n < darwinPathAt {
				continue
			}
			// Sign-extend 32-bit device ID to match Stat_t.Dev.
			dev := uint64(int32(binary.LittleEndian.Uint32(record[darwinDevAt:])))
			ino := binary.LittleEndian.Uint64(record[darwinInoAt:])
			target := foreignText(record[darwinPathAt:n])
			if watched[[2]uint64{dev, ino}] || named[strings.ToLower(filepath.Clean(target))] && known && dev == device {
				out = append(out, Holder{PID: pid, Target: target})
			}
		}
	}
	return out
}

// foreignIdentity returns the device and inode numbers for path, following symlinks.
func foreignIdentity(path string) (uint64, uint64, error) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil {
		return 0, 0, err
	}
	return uint64(st.Dev), uint64(st.Ino), nil
}

// foreignText returns the NUL-terminated string prefix from field.
func foreignText(field []byte) string {
	if end := bytes.IndexByte(field, 0); end >= 0 {
		field = field[:end]
	}
	return string(field)
}

// foreignArguments parses argv and env from the kern.procargs2 sysctl for pid, returning false if unavailable.
func foreignArguments(pid int) ([]string, map[string]string, bool) {
	record, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(record) < 4 {
		return nil, nil, false
	}
	count := int(int32(binary.LittleEndian.Uint32(record)))
	rest := record[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 || count < 0 {
		return nil, nil, false
	}
	rest = bytes.TrimLeft(rest[end:], "\x00")
	var argv []string
	for len(argv) < count && len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			argv, rest = append(argv, string(rest)), nil
			break
		}
		argv, rest = append(argv, string(rest[:end])), rest[end+1:]
	}
	env := map[string]string{}
	for len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end == 0 {
			break
		}
		entry := rest
		if end > 0 {
			entry, rest = rest[:end], rest[end+1:]
		} else {
			rest = nil
		}
		name, value, ok := strings.Cut(string(entry), "=")
		if _, seen := env[name]; ok && name != "" && !seen {
			env[name] = value
		}
	}
	return argv, env, true
}

// Argv returns the command-line arguments for pid, or nil if unavailable.
func Argv(pid int) []string {
	argv, _, ok := foreignArguments(pid)
	if !ok || len(argv) == 0 {
		return nil
	}
	return argv
}

// Environ returns the environment variables for pid (first occurrence wins), or nil if unavailable.
func Environ(pid int) map[string]string {
	_, env, ok := foreignArguments(pid)
	if !ok {
		return nil
	}
	return env
}

// WorkDir returns the working directory of pid, or empty if unavailable.
func WorkDir(pid int) string {
	record := make([]byte, foreignFoldersSize)
	n, err := darwinProcInfo(darwinPidInfo, pid, foreignFolders, 0, record)
	if err != nil || n <= foreignCwdAt {
		return ""
	}
	return foreignText(record[foreignCwdAt:n])
}

// WriteLocks returns false because macOS does not expose a readable system lock table.
func WriteLocks(string) ([]string, bool) { return nil, false }
