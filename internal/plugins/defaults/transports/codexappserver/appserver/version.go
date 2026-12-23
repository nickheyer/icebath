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
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Least is the minimum Codex version supported by the app server protocol.
var Least = Version{0, 125, 0}

// Rejecting is the minimum Codex version accepting rejection reasons in legacy v1 approvals.
var Rejecting = Version{0, 145, 0}

// Efforts is the minimum Codex version supporting reasoning efforts above xhigh.
var Efforts = Version{0, 138, 0}

// Version probe timeout, stdout/stderr capture limit, and error snippet length.
const (
	versionWait   = 15 * time.Second
	versionOutput = 64 << 10
	versionShown  = 2000
)

// capped buffers up to limit bytes while discarding excess output so Write always succeeds.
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

// Version represents a semantic major.minor.patch Codex release.
type Version [3]int

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

// Before reports whether v is earlier than other.
func (v Version) Before(other Version) bool {
	for i := range v {
		if v[i] != other[i] {
			return v[i] < other[i]
		}
	}
	return false
}

// Zero reports whether v is unset.
func (v Version) Zero() bool {
	return v == Version{}
}

// versioned matches a semantic version triple, compiled on first use.
var versioned = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`) })

// ParseVersion extracts a semantic version triple from text, returning false if none is found.
func ParseVersion(text string) (Version, bool) {
	found := versioned().FindStringSubmatch(text)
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

// Check runs `command --version` with env and parses the reported Codex version.
func Check(ctx context.Context, command string, env map[string]string) (Version, error) {
	ctx, cancel := context.WithTimeout(ctx, versionWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, "--version")
	cmd.Env = proc.Environ(env)
	cmd.WaitDelay = time.Second
	proc.HideWindow(cmd)
	// Cap captured output so verbose binaries cannot exhaust memory.
	out := &capped{limit: versionOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	said := strs.Fit(strings.TrimSpace(strings.ToValidUTF8(out.String(), "�")), versionShown, " ... [cut]")
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return Version{}, fmt.Errorf("%s --version timed out after %s.", command, versionWait)
	case errors.Is(err, exec.ErrNotFound):
		return Version{}, fmt.Errorf("Program %s was not found.", command)
	case err != nil:
		if said != "" {
			return Version{}, fmt.Errorf("%s --version failed: %s", command, said)
		}
		return Version{}, fmt.Errorf("%s --version failed: %v.", command, err)
	}
	v, ok := ParseVersion(said)
	if !ok {
		return Version{}, fmt.Errorf("%s --version did not report a Codex version and may be a different binary. Output: %s", command,
			said)
	}
	return v, nil
}
