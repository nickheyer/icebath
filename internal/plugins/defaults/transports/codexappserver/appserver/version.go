package appserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Oldest release of Codex the runtime takes: the first whose app server carries every request and answer it uses
var Least = Version{0, 125, 0}

// Release from which a refusal of the first protocol's approvals carries its reason
var Rejecting = Version{0, 145, 0}

// Release from which a turn takes any effort its model names, max and ultra among them. Those before take none above xhigh
var Efforts = Version{0, 138, 0}

// How long `codex --version` is given, the bytes of what it prints that are read, and the characters of it a failure quotes
const (
	versionWait   = 15 * time.Second
	versionOutput = 64 << 10
	versionShown  = 2000
)

// Output of a program kept up to a limit, the rest read and dropped
type capped struct {
	bytes.Buffer
	limit int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.limit - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Major, minor and patch of a release of Codex
type Version [3]int

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

// Whether the release is older than the other
func (v Version) Before(other Version) bool {
	for i := range v {
		if v[i] != other[i] {
			return v[i] < other[i]
		}
	}
	return false
}

// Whether no release is known
func (v Version) Zero() bool {
	return v == Version{}
}

var versioned = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// Release a text names, such as what `codex --version` prints or the user agent of the handshake. false when it names none
func ParseVersion(text string) (Version, bool) {
	found := versioned.FindStringSubmatch(text)
	if found == nil {
		return Version{}, false
	}
	var v Version
	for i := range v {
		n, err := strconv.Atoi(found[i+1])
		if err != nil {
			return Version{}, false
		}
		v[i] = n
	}
	return v, true
}

// Release of the program as `codex --version` prints it, run with the environment given. An error in words a user reads when it does not
// run or names no release
func Check(ctx context.Context, command string, env map[string]string) (Version, error) {
	ctx, cancel := context.WithTimeout(ctx, versionWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, "--version")
	cmd.Env = proc.Environ(env)
	cmd.WaitDelay = time.Second
	proc.HideWindow(cmd)
	// A program that prints without end is read no further than a release line needs
	out := &capped{limit: versionOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	said := strs.Fit(strings.TrimSpace(strings.ToValidUTF8(out.String(), "�")), versionShown, " ... [cut]")
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return Version{}, fmt.Errorf("%s --version did not answer within %s.", command, versionWait)
	case errors.Is(err, exec.ErrNotFound):
		return Version{}, fmt.Errorf("There is no program %s on this computer.", command)
	case err != nil:
		if said != "" {
			return Version{}, fmt.Errorf("%s --version failed: %s", command, said)
		}
		return Version{}, fmt.Errorf("%s --version failed: %v.", command, err)
	}
	v, ok := ParseVersion(said)
	if !ok {
		return Version{}, fmt.Errorf("%s --version named no release of Codex, so it may be another program of the same name. It said: %s", command,
			said)
	}
	return v, nil
}
