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

// The proc_info record of a process's working and root folders, PROC_PIDVNODEPATHINFO: two vnode_info_path records of 1176 bytes, the
// working folder first, each with its path after a vnode_info of 152 bytes
const (
	foreignFolders     = 9
	foreignFoldersSize = 2352
	foreignCwdAt       = 152
)

// foreignScan is the scan Foreign runs on macOS, which asks the kernel for the open files of each process through the proc_info calls
// that sidecars_darwin.go wraps. Each open file comes with its identity and the last path it had, both still readable after its name was
// removed. A file counts when its identity is that of the database or one of its files now, or when its path names one of them and it
// lies on the database's device, which is a generation of the file that the path no longer names: macOS marks no removed name. The
// kernel gives the path with every link resolved, and macOS file systems ignore case by default, so paths compare without regard to
// case. A process or a file that ends during the scan holds nothing. One the kernel refuses to describe, as it does for the processes
// of other users, is an unsure entry when suspect reports that it may hold the database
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
				out = append(out, Holder{Unsure: true, Target: fmt.Sprintf("the file %s can't be looked at: %v", name, err)})
			}
			continue
		}
		// A member of unknown identity stays named, yet enters no identity set, and a database of unknown identity leaves the device
		// unknown, so neither rule can match an open file to it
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
		return append(out, Holder{Unsure: true, Target: fmt.Sprintf("the list of processes can't be read: %v", err)})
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
				out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("the files %s has open can't be read: %v", Describe(pid),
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
					out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("open file %d of %s can't be read: %v", fd,
						Describe(pid), err)})
				}
				continue
			}
			if n < darwinPathAt {
				continue
			}
			// The device number is widened the way the signed device number of a stat is, so the two compare equal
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

// foreignIdentity returns the device and inode numbers of the file at path, its links followed, the device number widened from its
// signed 32 bits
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

// foreignText returns the text a kernel record keeps up to its first NUL byte
func foreignText(field []byte) string {
	if end := bytes.IndexByte(field, 0); end >= 0 {
		field = field[:end]
	}
	return string(field)
}

// foreignArguments reads the arguments and the environment of the process from the kernel's record of them, kern.procargs2: the count of
// arguments in 32 bits, the program's path and the NUL bytes that pad it, each argument ended by a NUL byte, then each variable ended by
// one, up to an empty string. The kernel gives the record for the processes of this user alone. False when it does not give it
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

// Argv returns the command line of the process, each argument as the process was given it. Nil when the kernel does not give it, as for a
// process of another user
func Argv(pid int) []string {
	argv, _, ok := foreignArguments(pid)
	if !ok || len(argv) == 0 {
		return nil
	}
	return argv
}

// Environ returns the environment of the process, the first of a repeated name winning. Nil when the kernel does not give it, as for a
// process of another user
func Environ(pid int) map[string]string {
	_, env, ok := foreignArguments(pid)
	if !ok {
		return nil
	}
	return env
}

// WorkDir returns the working folder of the process, empty when the kernel does not give it
func WorkDir(pid int) string {
	record := make([]byte, foreignFoldersSize)
	n, err := darwinProcInfo(darwinPidInfo, pid, foreignFolders, 0, record)
	if err != nil || n <= foreignCwdAt {
		return ""
	}
	return foreignText(record[foreignCwdAt:n])
}

// WriteLocks reports false: macOS keeps no table of file locks that a process can read
func WriteLocks(string) ([]string, bool) { return nil, false }
