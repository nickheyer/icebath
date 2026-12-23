package slash

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// freezeFlag matches one leading --freeze flag of /goal gate add: a double- or single-quoted path kept whole, or a bare
// comma-separated list of paths. It is compiled on first use.
var freezeFlag = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^--freeze(?:=|\s+)(?:"([^"]*)"|'([^']*)'|(\S+))\s*`)
})

// FrozenPaths splits the leading --freeze flags (repeatable) off the argument of /goal gate add and returns the command after them
// with every path they name. A flag without a path is refused rather than dropped, since dropping it would add the gate with less
// protection than was asked for.
func FrozenPaths(argument string) (string, []string, error) {
	var paths []string
	flag := freezeFlag()
	for {
		match := flag.FindStringSubmatchIndex(argument)
		if match == nil {
			break
		}
		var values []string
		switch {
		case match[2] >= 0:
			values = []string{argument[match[2]:match[3]]}
		case match[4] >= 0:
			values = []string{argument[match[4]:match[5]]}
		default:
			values = strings.Split(argument[match[6]:match[7]], ",")
		}
		for _, value := range values {
			if strings.TrimSpace(value) == "" {
				return "", nil, errors.New("Each --freeze needs a path, such as /goal gate add --freeze tests/test_api.py pytest.")
			}
		}
		paths = append(paths, values...)
		argument = argument[match[1]:]
	}
	command := strings.TrimSpace(argument)
	if command == "" {
		return "", nil, errors.New("Usage: /goal gate add [--freeze <path>] <command>. The command comes after the paths to freeze.")
	}
	return command, paths, nil
}

// Handles /fallbacks: checks the fallback models of the session's profile, sending each one a short request with --live.
func (c commands) fallbacks(ctx context.Context, call *slash.Call) (string, error) {
	live := false
	for _, word := range strings.Fields(call.Argument) {
		switch strings.ToLower(word) {
		case "--live", "live":
			live = true
		default:
			return "", errors.New("Usage: /fallbacks " + FallbacksUsage)
		}
	}
	return c.agent.FallbackReport(ctx, call.SessionID, live)
}
