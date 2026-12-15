package git

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Fetch budgets: a tags-only refresh is a ref listing plus a few tag objects, while filling shallow history or refetching trees
// transfers the commit graph.
const (
	tagRefreshWait = 30 * time.Second
	historyWait    = 15 * time.Minute
	configWait     = 30 * time.Second
)

// treeMaintenanceOff keeps git from writing a commit-graph in a partial clone. Once the graph carries changed-path data, any graph
// write over commits it has not seen needs their trees, one lazy fetch per commit, and each lazy fetch starts maintenance again.
// Automatic maintenance stays on, since its gc keeps the lazily fetched packs folded.
var treeMaintenanceOff = [][2]string{
	{"maintenance.commit-graph.enabled", "false"},
	{"gc.writeCommitGraph", "false"},
	{"fetch.writeCommitGraph", "false"},
}

// packCrash is the assertion git 2.53 and later print when a promisor fetch's index-pack hands pack-objects an object outside the
// promisor packs that leads to a missing one; packCrashEnds are the lines that confirm the helper aborted, which vary by build.
const packCrash = "should_include_obj should only be called on existing objects"

var packCrashEnds = []string{
	"pack-objects died of signal 6",
	"could not finish pack-objects to repack local links",
	"fetch-pack: invalid index-pack output",
}

// gitVersion matches the major and minor version in git --version output.
var gitVersion = regexp.MustCompile(`(\d+)\.(\d+)`)

// PartialFilter returns repo's own remote.origin.partialclonefilter, or empty for a clone that is not partial.
func PartialFilter(ctx context.Context, repo string, env map[string]string) string {
	promisor, _ := Output(ctx, repo, env, configWait, "config", "--get", "remote.origin.promisor")
	if !strings.EqualFold(strings.TrimSpace(promisor), "true") {
		return ""
	}
	filter, _ := Output(ctx, repo, env, configWait, "config", "--get", "remote.origin.partialclonefilter")
	return filter
}

// partial reports whether repo is a partial clone, whatever its filter.
func partial(ctx context.Context, repo string, env map[string]string) bool {
	promisor, _ := Output(ctx, repo, env, configWait, "config", "--get", "remote.origin.promisor")
	return strings.EqualFold(strings.TrimSpace(promisor), "true")
}

// DisableTreeMaintenance sets the keys that keep gc, fetch, and maintenance from writing a commit-graph in repo. A value already in
// place is not rewritten, so concurrent git never meets a config lock from this, and failures are logged rather than returned.
func DisableTreeMaintenance(ctx context.Context, repo string) {
	env := Env(ctx, nil)
	for _, setting := range treeMaintenanceOff {
		if current, _ := Output(ctx, repo, env, configWait, "config", "--local", "--get", setting[0]); current == setting[1] {
			continue
		}
		result, err := Run(ctx, repo, env, configWait, nil, "config", "--local", setting[0], setting[1])
		if err != nil || result.Code != 0 {
			log.Warn().Str("repo", repo).Msgf("Could not set %s=%s", setting[0], setting[1])
		}
	}
}

// SettlePartial persists the commit-graph-off keys on a partial clone; a full clone keeps git's stock maintenance. Failures are
// logged.
func SettlePartial(ctx context.Context, repo string) {
	if partial(ctx, repo, Env(ctx, nil)) {
		DisableTreeMaintenance(ctx, repo)
	}
}

// FetchGraph refreshes release tags and fills shallow history in one fetch. It never changes the clone's kind: a full clone fetches
// unfiltered and a partial clone repeats its own filter. The one deliberate change is a depth-limited full clone whose history is
// really missing, which unshallows as a blob-less partial clone, since an unfiltered unshallow downloads every file version ever
// committed; its existing packs are then marked as partial-clone packs and commit-graph writes turned off. extra adds refspecs to
// the same fetch. It reports whether the checkout was shallow.
func FetchGraph(ctx context.Context, repo string, env map[string]string, extra ...string) (bool, error) {
	shallow := shallowFile(ctx, repo)
	filter := PartialFilter(ctx, repo, env)
	converts := false
	if filter == "" && shallow != "" {
		if data, err := os.ReadFile(shallow); err == nil && len(missingParents(ctx, repo, grafts(data))) > 0 {
			converts, filter = true, "blob:none"
		}
	}
	args := FetchArgs("--quiet")
	wait := tagRefreshWait
	if shallow != "" {
		args, wait = append(args, "--unshallow"), historyWait
	}
	if filter != "" {
		args = append(args, "--filter="+filter)
	}
	args = append(append(args, "--no-tags", "--", "origin", "refs/tags/v*:refs/tags/v*"), extra...)
	result, err := Run(ctx, repo, env, wait, nil, args...)
	// git writes the partial-clone settings before it fetches, so a failed fetch converts the clone too.
	if converts {
		MarkPromisor(repo)
		DisableTreeMaintenance(ctx, repo)
	}
	if err != nil {
		return shallow != "", err
	}
	if result.Code != 0 {
		return shallow != "", fmt.Errorf("git fetch failed in %s: %s", repo, strings.TrimSpace(result.Stderr))
	}
	return shallow != "", nil
}

// HealShallow unshallows a stale depth-limited checkout before a bounded fetch of branch. From a depth-one clone far behind,
// fetching the branch makes the server send the ancestry of every side branch merged past the boundary, which cannot finish in a
// short budget, so the commit graph is fetched first with branch riding along. It reports whether the checkout was shallow.
func HealShallow(ctx context.Context, repo string, env map[string]string, branch string) (bool, error) {
	if shallowFile(ctx, repo) == "" {
		return false, nil
	}
	return FetchGraph(ctx, repo, env, branch)
}

// PackCrash reports whether a failed fetch's stderr is git's partial-clone pack-objects assertion.
func PackCrash(stderr string) bool {
	if !strings.Contains(stderr, packCrash) {
		return false
	}
	for _, end := range packCrashEnds {
		if strings.Contains(stderr, end) {
			return true
		}
	}
	return false
}

// FetchRecovering runs fetch and, when it fails on the partial-clone pack-objects assertion, marks repo's unmarked packs as
// partial-clone packs and runs the identical fetch once more. The retry's result is returned whatever its exit code, so callers
// keep their normal failure handling.
func FetchRecovering(repo string, fetch func() (*Result, error)) (*Result, error) {
	result, err := fetch()
	if err != nil || result.Code == 0 || !PackCrash(result.Stderr) {
		return result, err
	}
	MarkPromisor(repo)
	log.Info().Str("repo", repo).Msg("A partial-clone fetch hit the pack-objects crash, so its packs were marked and the fetch retried")
	return fetch()
}

// version returns git's major and minor version, or zeros when it cannot be read.
func version(ctx context.Context, env map[string]string) (int, int) {
	out, _ := Output(ctx, "", env, configWait, "--version")
	m := gitVersion.FindStringSubmatch(out)
	if m == nil {
		return 0, 0
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return major, minor
}

// treesComplete reports whether every tree in HEAD's history is local, checked offline.
func treesComplete(ctx context.Context, repo string, env map[string]string) bool {
	offline := maps.Clone(env)
	if offline == nil {
		offline = Env(ctx, nil)
	}
	offline["GIT_NO_LAZY_FETCH"] = "1"
	result, err := Run(ctx, repo, offline, 5*time.Minute, nil, "rev-list", "--objects", "--filter=blob:none", "--missing=print", "HEAD")
	if err != nil || result.Code != 0 {
		return false
	}
	for _, line := range Lines(result.Stdout) {
		if strings.HasPrefix(line, "?") {
			return false
		}
	}
	return true
}

// ErrTreesMissing reports that a treeless checkout's refetch did not bring every tree of its history.
var ErrTreesMissing = errors.New("The checked-out history is still missing trees after the refetch.")

// ConvertTreeless turns a treeless partial clone into a blob-less one. A treeless checkout asks the server for missing trees
// without saying which it has, so every checkout and path-filtered history walk downloads whole folder snapshots again. One
// refetch of the clone's refspec and tags brings every commit and tree while file contents stay on demand; the checked-out commit
// is refetched by name when its history still misses trees. The new filter is recorded only once that history is whole, so a
// failed or partial conversion stays treeless and is retried. Git before 2.36 has no refetch and is left as it is. It reports
// whether it converted.
func ConvertTreeless(ctx context.Context, repo string, env map[string]string) (bool, error) {
	if PartialFilter(ctx, repo, env) != "tree:0" {
		return false, nil
	}
	if major, minor := version(ctx, env); major < 2 || major == 2 && minor < 36 {
		return false, nil
	}
	// The per-command keys keep a fetch from starting a detached gc that would repack the whole refetch outside the budget.
	refetch := func(rest ...string) []string {
		return slices.Concat([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, FetchArgs("--quiet", "--refetch", "--filter=blob:none"), rest)
	}
	// A refused tag update fails the fetch after its objects landed, so the history check, not the exit status, decides.
	Run(ctx, repo, env, historyWait, nil, refetch("--tags", "--", "origin")...)
	if !treesComplete(ctx, repo, env) {
		head, ok := Output(ctx, repo, env, configWait, "rev-parse", "HEAD")
		if !ok {
			return false, errors.New("The checked-out commit could not be read.")
		}
		result, err := Run(ctx, repo, env, historyWait, nil, refetch("--", "origin", head)...)
		if err != nil {
			return false, err
		}
		if result.Code != 0 {
			return false, fmt.Errorf("git fetch failed in %s: %s", repo, strings.TrimSpace(result.Stderr))
		}
		if !treesComplete(ctx, repo, env) {
			return false, ErrTreesMissing
		}
	}
	result, err := Run(ctx, repo, env, configWait, nil, "config", "remote.origin.partialclonefilter", "blob:none")
	if err != nil {
		return false, err
	}
	if result.Code != 0 {
		return false, fmt.Errorf("git config failed in %s: %s", repo, strings.TrimSpace(result.Stderr))
	}
	return true, nil
}
