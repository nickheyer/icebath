package browser

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// usernsWait bounds how long the probe's child may take to be reaped once the kernel answered.
const usernsWait = 10 * time.Second

// usernsProbe asks the kernel whether this user may create a user namespace, the question Chromium asks before "No usable sandbox!".
// It starts a harmless child in a new user namespace rather than unsharing this process, which a threaded process cannot do anyway.
// standing reports an answer worth keeping: permission, EPERM (seccomp or a policy sysctl), or ENOSPC while user.max_user_namespaces
// is 0. A transient failure such as an exhausted per-user quota keeps the sandbox and is asked again at the next launch.
func usernsProbe() (blocked, standing bool) {
	if !fsx.Exists("/proc/self/ns/user") {
		return false, true
	}
	exe, err := exec.LookPath("true")
	if err != nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), usernsWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}
	err = cmd.Start()
	if err == nil {
		cmd.Wait()
		return false, true
	}
	errno, ok := errors.AsType[syscall.Errno](err)
	switch {
	case !ok:
		return false, false
	case errno == syscall.EPERM:
		return true, true
	case errno == syscall.ENOSPC && maxUserNamespaces() == "0":
		return true, true
	}
	return false, false
}

// maxUserNamespaces returns the user.max_user_namespaces sysctl, or empty when it cannot be read.
func maxUserNamespaces() string {
	data, err := os.ReadFile("/proc/sys/user/max_user_namespaces")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
