//go:build linux

package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/internal/server"
)

// Container account databases and the lock used by glibc lckpwdf and shadow tools.
const (
	passwdPath = "/etc/passwd"
	groupPath  = "/etc/group"
	pwdLock    = "/etc/.pwd.lock"
)

// pwdWait matches the lckpwdf timeout when waiting for the account database lock.
const pwdWait = 15 * time.Second

// table holds an account database as lines, preserving comments and blank lines.
type table struct {
	path    string
	lines   []string
	changed bool
}

// readTable reads the account database at path.
func readTable(path string) (*table, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSuffix(string(data), "\n")
	t := &table{path: path}
	if text != "" {
		t.lines = strings.Split(text, "\n")
	}
	return t, nil
}

// find returns the index of the first record with at least least colon-separated fields matching match, or -1 if none matches.
func (t *table) find(least int, match func(fields []string) bool) int {
	for i, line := range t.lines {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if fields := strings.Split(line, ":"); len(fields) >= least && match(fields) {
			return i
		}
	}
	return -1
}

// fields returns the colon-separated fields of line i.
func (t *table) fields(i int) []string {
	return strings.Split(t.lines[i], ":")
}

// set replaces line i with fields, or appends a new line when i is negative.
func (t *table) set(i int, fields []string) {
	line := strings.Join(fields, ":")
	if i < 0 {
		t.lines = append(t.lines, line)
	} else {
		t.lines[i] = line
	}
	t.changed = true
}

// write atomically writes modified account data via a temp file and rename, falling back to an in-place write for bind-mounted files.
func (t *table) write() error {
	if !t.changed {
		return nil
	}
	info, err := os.Lstat(t.path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file, so icebath will not modify it.", t.path)
	}
	st, _ := info.Sys().(*syscall.Stat_t)
	data := []byte(strings.Join(t.lines, "\n") + "\n")
	temp := t.path + "+"
	// Remove any leftover temp file from an interrupted write; the lock guarantees exclusivity.
	os.Remove(temp)
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if err := t.fill(f, st, info.Mode().Perm(), data); err != nil {
		f.Close()
		os.Remove(temp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, t.path); err != nil {
		os.Remove(temp)
		if !errors.Is(err, syscall.EBUSY) && !errors.Is(err, syscall.EXDEV) {
			return err
		}
		// O_NOFOLLOW without O_DIRECTORY rejects a symlink with ELOOP.
		in, err := os.OpenFile(t.path, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%s became a symlink during write, so icebath left it unchanged.", t.path)
		}
		if err != nil {
			return err
		}
		if _, err := in.Write(data); err != nil {
			in.Close()
			return err
		}
		if err := in.Sync(); err != nil {
			in.Close()
			return err
		}
		return in.Close()
	}
	if folder, err := os.Open(filepath.Dir(t.path)); err == nil {
		folder.Sync()
		folder.Close()
	}
	return nil
}

// fill writes data to f, restores ownership and permissions, and syncs to disk.
func (t *table) fill(f *os.File, st *syscall.Stat_t, mode os.FileMode, data []byte) error {
	if st != nil {
		if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// lockAccounts acquires an exclusive fcntl lock on pwdLock (matching lckpwdf) and runs work.
func lockAccounts(work func() error) error {
	f, err := os.OpenFile(pwdLock, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("Account database lock %s is a symlink, which icebath will not follow.", pwdLock)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0}
	for deadline := time.Now().Add(pwdWait); ; time.Sleep(100 * time.Millisecond) {
		err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lock)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EACCES) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Another program held account database lock %s for %s.", pwdLock, pwdWait)
		}
	}
	return work()
}

// lookup returns the account and supplementary group IDs for name, or false if not found.
func lookup(name string) (server.Account, bool, error) {
	passwd, err := readTable(passwdPath)
	if err != nil {
		return server.Account{}, false, err
	}
	at := passwd.find(7, func(fields []string) bool { return fields[0] == name })
	if at < 0 {
		return server.Account{}, false, nil
	}
	fields := passwd.fields(at)
	uid, errUID := strconv.Atoi(fields[2])
	gid, errGID := strconv.Atoi(fields[3])
	if errUID != nil || errGID != nil {
		return server.Account{}, false, fmt.Errorf("The entry for %s in %s has non-numeric IDs.", name, passwdPath)
	}
	account := server.Account{Name: name, UID: uid, GID: gid, Home: fields[5], Shell: fields[6]}
	group, err := readTable(groupPath)
	if err != nil {
		return server.Account{}, false, err
	}
	for i := range group.lines {
		if strings.HasPrefix(group.lines[i], "#") {
			continue
		}
		g := group.fields(i)
		if len(g) < 4 || !slices.Contains(strings.Split(g[3], ","), name) {
			continue
		}
		if id, err := strconv.Atoi(g[2]); err == nil && id != gid && !slices.Contains(account.Groups, id) {
			account.Groups = append(account.Groups, id)
		}
	}
	return account, true, nil
}

// remap updates the UID and GID of account name (non-zero values only), allowing duplicate IDs like usermod/groupmod -o.
func remap(name string, uid, gid int) ([]string, error) {
	var done []string
	err := lockAccounts(func() error {
		passwd, err := readTable(passwdPath)
		if err != nil {
			return err
		}
		group, err := readTable(groupPath)
		if err != nil {
			return err
		}
		at := passwd.find(7, func(fields []string) bool { return fields[0] == name })
		if at < 0 {
			return fmt.Errorf("The container image has no account named %s.", name)
		}
		fields := passwd.fields(at)
		was := fields[2]
		if uid > 0 && strconv.Itoa(uid) != was {
			wanted := strconv.Itoa(uid)
			line := "Changed UID of " + name + " from " + was + " to " + wanted + "."
			if other := passwd.find(7, func(f []string) bool { return f[2] == wanted && f[0] != name }); other >= 0 {
				line += " Image account " + passwd.fields(other)[0] + " shares that UID, so both accounts own the same files."
			}
			fields[2] = wanted
			passwd.set(at, fields)
			done = append(done, line)
		}
		if old := fields[3]; gid > 0 && strconv.Itoa(gid) != old {
			wanted := strconv.Itoa(gid)
			own := group.find(3, func(g []string) bool { return g[0] == name })
			if own < 0 {
				own = group.find(3, func(g []string) bool { return g[2] == old })
			}
			line := "Changed GID of " + name + " from " + old + " to " + wanted + "."
			if other := group.find(3, func(g []string) bool { return g[2] == wanted && (own < 0 || g[0] != group.fields(own)[0]) }); other >= 0 {
				line += " Group " + group.fields(other)[0] + " shares that GID."
			}
			if own < 0 {
				group.set(-1, []string{name, "x", wanted, ""})
			} else {
				g := group.fields(own)
				for len(g) < 4 {
					g = append(g, "")
				}
				g[2] = wanted
				group.set(own, g)
			}
			fields[3] = wanted
			passwd.set(at, fields)
			done = append(done, line)
		}
		// Write group before passwd so the primary GID in passwd always references an existing group.
		if err := group.write(); err != nil {
			return err
		}
		return passwd.write()
	})
	return done, err
}

// addMember adds name to the group with GID gid, creating a group named called (or a fallback) if missing, and returns the group name.
func addMember(name string, gid int, called string) (string, error) {
	joined := ""
	err := lockAccounts(func() error {
		group, err := readTable(groupPath)
		if err != nil {
			return err
		}
		id := strconv.Itoa(gid)
		at := group.find(3, func(g []string) bool { return g[2] == id })
		if at < 0 {
			for _, candidate := range []string{called, "host" + called, called + "-" + id} {
				if group.find(3, func(g []string) bool { return g[0] == candidate }) < 0 {
					group.set(-1, []string{candidate, "x", id, name})
					joined = candidate
					return group.write()
				}
			}
			return fmt.Errorf("Groups %s, host%s, and %s-%s already exist with different GIDs.", called, called, called, id)
		}
		g := group.fields(at)
		for len(g) < 4 {
			g = append(g, "")
		}
		joined = g[0]
		members := strings.FieldsFunc(g[3], func(r rune) bool { return r == ',' })
		if slices.Contains(members, name) {
			return nil
		}
		g[3] = strings.Join(append(members, name), ",")
		group.set(at, g)
		return group.write()
	})
	return joined, err
}
