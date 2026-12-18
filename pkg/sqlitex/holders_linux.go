//go:build linux

package sqlitex

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// foreignScan inspects /proc/<pid>/fd on Linux, matching open descriptors by device/inode or deleted path on the database device.
// Unreadable entries fail closed as Unsure holders when matching a watched path or when suspect(pid) is true.
func foreignScan(path string, suspect func(pid int) bool, stop *atomic.Bool) []Holder {
	var out []Holder
	family := foreignFamily(path)
	named := map[string]bool{}
	watched := map[[2]uint64]bool{}
	var device uint64
	known := false
	for i, name := range family {
		named[name] = true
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
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return append(out, Holder{Unsure: true, Target: fmt.Sprintf("cannot read /proc: %v", err)})
	}
	own := os.Getpid()
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == own {
			continue
		}
		if stop.Load() {
			return out
		}
		dir := filepath.Join("/proc", entry.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			if !foreignGone(err) && suspect(pid) {
				out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("cannot read open files of %s: %v", Describe(pid),
					err)})
			}
			continue
		}
		for _, fd := range fds {
			if stop.Load() {
				return out
			}
			link := filepath.Join(dir, fd.Name())
			target, err := os.Readlink(link)
			if err != nil {
				if !foreignGone(err) && suspect(pid) {
					out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("cannot read open file %s of %s: %v", link,
						Describe(pid), err)})
				}
				continue
			}
			names := named[foreignCanonical(target)]
			dev, ino, err := foreignIdentity(link)
			if err != nil {
				if !foreignGone(err) && (names || suspect(pid)) {
					out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("cannot stat open file %s of %s: %v",
						target, Describe(pid), err)})
				}
				continue
			}
			if watched[[2]uint64{dev, ino}] || names && strings.HasSuffix(target, foreignDeleted) && known && dev == device {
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

// foreignCanonical strips any " (deleted)" suffix and cleans target.
func foreignCanonical(target string) string {
	return filepath.Clean(strings.TrimSuffix(target, foreignDeleted))
}

// Argv returns the command-line arguments for pid from /proc, or nil if unavailable.
func Argv(pid int) []string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(data) == 0 {
		return nil
	}
	argv := strings.Split(string(data), "\x00")
	if argv[len(argv)-1] == "" {
		argv = argv[:len(argv)-1]
	}
	if len(argv) == 0 {
		return nil
	}
	return argv
}

// Environ returns the environment variables for pid from /proc (first occurrence wins), or nil if unavailable.
func Environ(pid int) map[string]string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return nil
	}
	env := map[string]string{}
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		name, value, ok := strings.Cut(string(entry), "=")
		if _, seen := env[name]; ok && name != "" && !seen {
			env[name] = value
		}
	}
	return env
}

// WorkDir returns the working directory of pid from /proc, or empty if unavailable.
func WorkDir(pid int) string {
	dir, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
	if err != nil {
		return ""
	}
	return foreignCanonical(dir)
}

// WriteLocks describes active write locks from /proc/locks on path or its sidecars.
// Returns false if /proc/locks cannot be read.
func WriteLocks(path string) ([]string, bool) {
	files := map[[2]uint64]string{}
	for _, name := range foreignFamily(path) {
		if dev, ino, err := foreignIdentity(name); err == nil && foreignKnown(dev, ino) {
			files[[2]uint64{dev, ino}] = filepath.Base(name)
		}
	}
	data, err := readProcLocks()
	if err != nil {
		return nil, false
	}
	var out []string
	seen := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		// Fields: index, type, mode, access, pid, major:minor:inode, start, end. Blocked waiters contain "->" and shift indices.
		fields := strings.Fields(line)
		if len(fields) < 8 || fields[3] != "WRITE" {
			continue
		}
		parts := strings.Split(fields[5], ":")
		if len(parts) != 3 {
			continue
		}
		major, majorErr := strconv.ParseUint(parts[0], 16, 32)
		minor, minorErr := strconv.ParseUint(parts[1], 16, 32)
		ino, inoErr := strconv.ParseUint(parts[2], 10, 64)
		if majorErr != nil || minorErr != nil || inoErr != nil {
			continue
		}
		file, ok := files[[2]uint64{unix.Mkdev(uint32(major), uint32(minor)), ino}]
		if !ok {
			continue
		}
		start, err := strconv.ParseInt(fields[6], 10, 64)
		if err != nil {
			continue
		}
		owner := "An open file description lock (owner PID unavailable)"
		if pid, err := strconv.Atoi(fields[4]); err == nil && pid > 0 {
			owner = Describe(pid)
		}
		entry := fmt.Sprintf("%s has the %s lock on %s", owner, foreignLockKind(file, start, fields[7]), file)
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out, true
}

// readProcLocks snapshots /proc/locks using a large initial buffer so Linux seq_file renders active locks in one read syscall when possible.
func readProcLocks() ([]byte, error) {
	f, err := os.Open("/proc/locks")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 0, 256<<10)
	for {
		if len(buf) == cap(buf) {
			next := make([]byte, len(buf), cap(buf)*2)
			copy(next, buf)
			buf = next
		}
		n, err := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
	}
}

// foreignLockKind maps a SQLite byte-range offset in file to its lock name.
func foreignLockKind(file string, start int64, end string) string {
	if strings.HasSuffix(file, "-shm") {
		switch {
		case start == 120:
			return "WAL write"
		case start == 121:
			return "WAL checkpoint"
		case start == 122:
			return "WAL recover"
		case start >= 123 && start <= 127:
			return fmt.Sprintf("WAL read slot %d", start-123)
		case start == 128:
			return "shared memory dead-man"
		}
		return fmt.Sprintf("shared memory bytes %d-%s", start, end)
	}
	switch start {
	case pendingByte:
		return "PENDING"
	case pendingByte + 1:
		return "RESERVED"
	case sharedFirst:
		return "SHARED range"
	}
	return fmt.Sprintf("database bytes %d-%s", start, end)
}
