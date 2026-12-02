//go:build linux

package server

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

// Makes this process the account for good, as one started as root in the container image: its groups, its gid and its uid set on every
// thread, real, effective and saved alike, after which the kernel leaves it no right of root; then the login environment of the account
// and a working folder it may enter. Verified on every thread before anything else of the process runs, and a process that could take
// root back ends at once. Nothing for the zero account
func (s *Server) Become(account Account) error {
	if !account.Named() {
		return nil
	}
	groups := []int{account.GID}
	for _, gid := range account.Groups {
		if !slices.Contains(groups, gid) {
			groups = append(groups, gid)
		}
	}
	// Go sets each of these on every thread of the process, through the runtime or through the C library where it is linked
	if err := syscall.Setgroups(groups); err != nil {
		return unbecome(account, "its groups", err)
	}
	if err := syscall.Setresgid(account.GID, account.GID, account.GID); err != nil {
		return unbecome(account, "its gid", err)
	}
	if err := syscall.Setresuid(account.UID, account.UID, account.UID); err != nil {
		return unbecome(account, "its uid", err)
	}
	// A change of ids makes a process undumpable, its files in /proc root's; it is an ordinary process of the account again
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0); err != nil {
		log.Warn().Err(err).Msg("This process stays undumpable after it became the account of the image")
	}
	if err := verify(account, groups); err != nil {
		return err
	}
	os.Setenv("HOME", account.Home)
	os.Setenv("USER", account.Name)
	os.Setenv("LOGNAME", account.Name)
	if account.Shell != "" {
		os.Setenv("SHELL", account.Shell)
	}
	if account.Runtime != "" {
		os.Setenv("XDG_RUNTIME_DIR", account.Runtime)
	} else {
		os.Unsetenv("XDG_RUNTIME_DIR")
	}
	for _, name := range []string{"SUDO_USER", "SUDO_UID", "SUDO_GID", "SUDO_COMMAND", "SUDO_HOME", "SUDO_PS1"} {
		os.Unsetenv(name)
	}
	if unix.Access(".", unix.X_OK) != nil {
		if err := os.Chdir(account.Home); err != nil {
			log.Warn().Err(err).Msg("The working folder of this process is one the account of the image can't enter")
		}
	}
	s.mu.Lock()
	s.became = account
	s.mu.Unlock()
	log.Info().Str("account", account.Name).Int("uid", account.UID).Int("gid", account.GID).Ints("groups", groups).
		Msg("icebath works as the account of its image")
	return nil
}

// Refusal of a start whose switch to the account failed, which then never runs as root
func unbecome(account Account, what string, err error) error {
	return fmt.Errorf("icebath could not give this process %s of the account %s of its image (%v), so it did not start rather than run as "+
		"root. Start the container with the rights to change ids, which Docker gives a container unless they are dropped, or set %s=1 "+
		"to run as root.", what, account.Name, err, StayRoot)
}

// Whether every thread of the process is the account alone: each column of Uid and Gid of each /proc/self/task/*/status the account's,
// its groups exactly those set, no capability permitted, effective or ambient; and that root can't be taken back on this thread
func verify(account Account, groups []int) error {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return fmt.Errorf("icebath could not see whether every thread of it became the account %s of its image: %w", account.Name, err)
	}
	for _, task := range tasks {
		data, err := os.ReadFile("/proc/self/task/" + task.Name() + "/status")
		if err != nil {
			// A thread that ended meanwhile holds nothing
			continue
		}
		if wrong := unlike(string(data), account, groups); wrong != "" {
			return fmt.Errorf("A thread of icebath is not the account %s of its image after the switch: %s. It did not start.", account.Name,
				wrong)
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	minus := ^uintptr(0)
	for _, call := range []uintptr{unix.SYS_SETRESUID, unix.SYS_SETRESGID} {
		if _, _, errno := unix.RawSyscall(call, minus, 0, minus); errno == 0 {
			fmt.Fprintln(os.Stderr, "icebath took root back after it became the account "+account.Name+" of its image, so it ends now.")
			os.Exit(1)
		}
	}
	return nil
}

// What of the status of a thread is not the account's: an id other than its own, groups other than those set, or a capability; empty when
// nothing is
func unlike(status string, account Account, groups []int) string {
	for line := range strings.Lines(status) {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		switch name {
		case "Uid", "Gid":
			want := account.UID
			if name == "Gid" {
				want = account.GID
			}
			for _, field := range fields {
				if field != strconv.Itoa(want) {
					return name + " " + strings.Join(fields, " ")
				}
			}
		case "Groups":
			var held []int
			for _, field := range fields {
				if gid, err := strconv.Atoi(field); err == nil {
					held = append(held, gid)
				}
			}
			if !sameGroups(held, groups) {
				return "groups " + strings.Join(fields, " ")
			}
		case "CapPrm", "CapEff", "CapAmb":
			if len(fields) > 0 {
				if caps, err := strconv.ParseUint(fields[0], 16, 64); err != nil || caps != 0 {
					return name + " " + fields[0]
				}
			}
		}
	}
	return ""
}

// Whether the two lists hold the same groups, whatever their order
func sameGroups(a, b []int) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}
