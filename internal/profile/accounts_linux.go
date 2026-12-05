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

	"github.com/nickheyer/icebath/v2/internal/server"
)

// The account databases of the image, and the lock glibc's lckpwdf and the shadow tools take before they change them
const (
	passwdPath = "/etc/passwd"
	groupPath  = "/etc/group"
	pwdLock    = "/etc/.pwd.lock"
)

// Longest the lock of the account databases is waited for, as lckpwdf waits
const pwdWait = 15 * time.Second

// One account database as its lines, comments and blank lines kept in their place
type table struct {
	path    string
	lines   []string
	changed bool
}

// The database at the path as it is now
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

// Index of the first line of fields the match takes, -1 for none. Comments and lines of too few fields are no records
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

// Fields of the line at the index
func (t *table) fields(i int) []string {
	return strings.Split(t.lines[i], ":")
}

// Puts the fields on the line at the index, a line added at the end for -1
func (t *table) set(i int, fields []string) {
	line := strings.Join(fields, ":")
	if i < 0 {
		t.lines = append(t.lines, line)
	} else {
		t.lines[i] = line
	}
	t.changed = true
}

// Writes the database once changed, as the shadow tools do: whole into a file beside it with its mode and owner, synced, renamed over it,
// and its folder synced. A database the system mounted in its place, which can't be renamed over, is written in place instead
func (t *table) write() error {
	if !t.changed {
		return nil
	}
	info, err := os.Lstat(t.path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file, so icebath does not change it.", t.path)
	}
	st, _ := info.Sys().(*syscall.Stat_t)
	data := []byte(strings.Join(t.lines, "\n") + "\n")
	temp := t.path + "+"
	// One left by a change cut short. The lock this process holds says no other change is under way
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
		// O_NOFOLLOW without O_DIRECTORY refuses a link with ELOOP
		in, err := os.OpenFile(t.path, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%s turned into a link while icebath wrote it, so it was left alone.", t.path)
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

// Gives the file the owner and mode of the database and its text, synced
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

// Runs the work while this process holds the lock of the account databases, as lckpwdf takes it: a write lock of the whole lock file,
// waited for at most pwdWait
func lockAccounts(work func() error) error {
	f, err := os.OpenFile(pwdLock, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("The account database lock %s is a link, which icebath never follows here.", pwdLock)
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
			return fmt.Errorf("Another program kept the account database lock %s for %s.", pwdLock, pwdWait)
		}
	}
	return work()
}

// The account of the name as the databases give it, its groups those that list it as a member. false when there is none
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
		return server.Account{}, false, fmt.Errorf("The line for %s in %s has non-numeric ids.", name, passwdPath)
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

// remap gives the named account the requested uid and gid, where a zero id leaves that id unchanged: the uid in its passwd line, and the
// gid in that line and in its own group (the group with its name, otherwise the group with its old gid). An id that another account or
// group already has is still used, matching usermod -o and groupmod -o. It returns what was done, as sentences for the user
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
			return fmt.Errorf("The image has no account named %s.", name)
		}
		fields := passwd.fields(at)
		was := fields[2]
		if uid > 0 && strconv.Itoa(uid) != was {
			wanted := strconv.Itoa(uid)
			line := "The account " + name + " takes the uid " + wanted + " in place of " + was + "."
			if other := passwd.find(7, func(f []string) bool { return f[2] == wanted && f[0] != name }); other >= 0 {
				line += " The image account " + passwd.fields(other)[0] + " has that uid too, so both accounts own the same files."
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
			line := "The account " + name + " takes the gid " + wanted + " in place of " + old + "."
			if other := group.find(3, func(g []string) bool { return g[2] == wanted && (own < 0 || g[0] != group.fields(own)[0]) }); other >= 0 {
				line += " The group " + group.fields(other)[0] + " of the image has that gid too."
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
		// The group first, so the gid of the passwd line always names one
		if err := group.write(); err != nil {
			return err
		}
		return passwd.write()
	})
	return done, err
}

// Adds the account of the name to the members of the group of the id, made with the name given, or host and that name when another id
// has it, should the image have no group of the id. The name of the group it joined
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
			return fmt.Errorf("The image has groups named %s, host%s and %s-%s already, each of another gid.", called, called, called, id)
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
