//go:build linux || darwin

package fence

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// trialScript verifies that an isolation mechanism blocks writes inside the kept folder,
// allows writes to a sibling file outside it, and preserves the calling user's UID.
// Each redirection runs in a subshell because a failed redirection on ":" exits POSIX sh.
const trialScript = `if (: >"$1/kept/file") 2>/dev/null; then echo wrote; fi; (: >"$1/free") && id -u`

// proven runs trialScript under begin against a scratch directory with a protected "kept" subfolder
// and returns nil only if writes to kept fail, writes to free succeed, and the UID matches os.Getuid.
func proven(scratch string, begin func(*exec.Cmd) error) error {
	cmd := exec.Command("/bin/sh", "-c", trialScript, "sh", scratch)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := begin(cmd); err != nil {
		return err
	}
	if err := cmd.Wait(); err != nil {
		return err
	}
	if got := strings.TrimSpace(out.String()); got != strconv.Itoa(os.Getuid()) {
		return fmt.Errorf("trial command returned %q", got)
	}
	return nil
}
