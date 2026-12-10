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

// Become permanently drops root privileges and switches all process threads to account.
// It updates groups, GID, UID, environment variables, and working directory, and exits immediately if root can be regained.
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
	// Go applies credential syscalls across every OS thread via the runtime or libc.
	if err := syscall.Setgroups(groups); err != nil {
		return unbecome(account, "supplementary groups", err)
	}
	if err := syscall.Setresgid(account.GID, account.GID, account.GID); err != nil {
		return unbecome(account, "GID", err)
	}
	if err := syscall.Setresuid(account.UID, account.UID, account.UID); err != nil {
		return unbecome(account, "UID", err)
	}
	// Restore dumpable state so /proc entries belong to the switched user rather than root.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0); err != nil {
		log.Warn().Err(err).Msg("Process remains undumpable after switching to container user")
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
			log.Warn().Err(err).Msg("Container user cannot access the current working directory")
		}
	}
	s.mu.Lock()
	s.became = account
	s.mu.Unlock()
	log.Info().Str("account", account.Name).Int("uid", account.UID).Int("gid", account.GID).Ints("groups", groups).
		Msg("Switched process to container user")
	return nil
}

// unbecome returns an error when dropping root privileges fails so the server never runs as root unexpectedly.
func unbecome(account Account, what string, err error) error {
	return fmt.Errorf("icebath could not switch %s for container user %s (%v), so startup aborted instead of running as "+
		"root. Start the container with capabilities to change user IDs (Docker default), or set %s=1 "+
		"to run as root.", what, account.Name, err, StayRoot)
}

// verify confirms every OS thread has the target UID, GID, groups, and zero capabilities, and cannot regain root.
func verify(account Account, groups []int) error {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return fmt.Errorf("failed to verify thread credentials for container user %s: %w", account.Name, err)
	}
	for _, task := range tasks {
		data, err := os.ReadFile("/proc/self/task/" + task.Name() + "/status")
		if err != nil {
			// Ignore threads that exited during inspection.
			continue
		}
		if wrong := unlike(string(data), account, groups); wrong != "" {
			return fmt.Errorf("thread credential mismatch for container user %s (%s). Startup aborted.", account.Name,
				wrong)
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	minus := ^uintptr(0)
	for _, call := range []uintptr{unix.SYS_SETRESUID, unix.SYS_SETRESGID} {
		if _, _, errno := unix.RawSyscall(call, minus, 0, minus); errno == 0 {
			fmt.Fprintln(os.Stderr, "icebath regained root privileges after switching to container user "+account.Name+". Exiting immediately.")
			os.Exit(1)
		}
	}
	return nil
}

// unlike returns a description of the first credential or capability mismatch in a /proc status file, or empty if all match.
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

// sameGroups reports whether two group ID slices contain the same unique IDs regardless of order.
func sameGroups(a, b []int) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}
