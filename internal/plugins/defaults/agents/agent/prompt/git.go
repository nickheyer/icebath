package prompt

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/git"
)

// Inspects git repositories using hardened internal/git environments that disable prompts, pagers, editors, hooks, and external filter drivers.

const gitTimeout = 2500 * time.Millisecond

// Runs git with a short timeout and returns trimmed stdout, or empty on failure.
func gitProbe(ctx context.Context, env map[string]string, args ...string) string {
	env = maps.Clone(env)
	env["GIT_NO_LAZY_FETCH"] = "1"
	result, err := git.Run(ctx, "", env, gitTimeout, nil, args...)
	if err != nil || result.Code != 0 {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}
