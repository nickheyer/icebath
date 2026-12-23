package detect

import (
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

// Remote repository write rule descriptions, used as separate allowlist keys so approving one action does not grant others.
const (
	GhPrMerge      = "gh pr merge (merges a pull request)"
	GhApiWrite     = "gh api write (POST/PUT/PATCH/DELETE or GraphQL mutation)"
	GhRelease      = "gh release create/delete"
	GhReleaseEdit  = "gh release edit (changes a published release)"
	GitPushDefault = "git push to main/master (default branch)"
	GitPushAll     = "git push --all/--mirror (includes the default branch)"
)

// Building blocks for linear-time remote-write patterns (possessive quantifiers avoid catastrophic backtracking).
const (
	// gh subcommand options taking at most one separate value before the action verb.
	remoteGhOpts = `(?:\s++-[^\s;&|]++(?:\s++[^\s;&|-][^\s;&|]*+)?)*?\s++`
	// Single command segment where quoted strings are atomic so quoted flags do not match.
	remoteSegment = `(?:[^;&|\n'"]|'[^']*'|"(?:[^"\\]|\\.)*")*?`
	// Single command segment ending at an unquoted # comment so exemptions in comments are ignored.
	remoteArgs = `(?:[^;&|\n'"#]|'[^']*'|"(?:[^"\\]|\\.)*")*?`
	// Boundary immediately after a shell word.
	remoteWordEnd = `(?=[\s;&|)<>]|$)`
	// Read-only gh api HTTP method flag.
	apiReadMethod = `(?:-X|--method)(?:\s++|=)?["']?(?:get|head)\b`
	// Negative lookahead verifying no unquoted --dry-run or -n flag follows in the push segment.
	pushDryRun = `(?!` + remoteArgs + `(?<!\s-o)(?<!--push-option)\s(?:--dry-run|-n)` + remoteWordEnd + `)`
	// Single shell word inside git push arguments.
	pushWord = `(?:[^\s;&|<>()'"#]|'[^']*'|"(?:[^"\\]|\\.)*")++`
	// git push options that consume the following word as a value.
	pushValueOption = `(?:-o|--push-option|--repo|--receive-pack|--exec)`
	// Shell redirection skipped during push argument scanning.
	pushRedirect = `\s*+[0-9]*+(?:&>>?|>>?&?|<<?)\s*+` + pushWord
	// Non-redirection push argument.
	pushArgWord = `(?![0-9]*+[<>])` + pushWord
	// One push argument, pairing value options with their operand.
	pushArg = `(?:` + pushRedirect + `|\s++(?:` + pushValueOption + `\s++` + pushWord + `|(?!` + pushValueOption + `\s)` + pushArgWord + `))`
	// One push option preceding the repository operand.
	pushOption = `(?:` + pushRedirect + `|\s++(?:` + pushValueOption + `\s++` + pushWord + `|(?!` + pushValueOption + `\s)(?=-)` +
		pushArgWord + `))`
	// Options and repository operand (or --repo value) before push refspecs.
	pushToRepo = `(?:(?:` + pushOption + `)*+\s++(?!-)` + pushArgWord + `|(?:` + pushArg + `)*?\s++--repo(?:=|\s++)` + pushWord + `)`
	// Refspec targeting main or master (excluding branch names like feature-main or main-fix).
	defaultBranchRefspec = `\s++["']?\+?(?:[^\s:;&|<>'"]*+:)?(?:refs/heads/)?(?:main|master)["']?` + remoteWordEnd
)

// Matches gh in command position, skipping -R/--repo options.
var remoteGh = cmdPos + `gh\b(?:\s++(?:-R|--repo)(?:\s++|=)[^\s;&|]++)*+\s++`

// Remote-write rules in evaluation order, matched against flag-case-preserving lowered text.
var remoteWrites = sync.OnceValue(func() []compiled {
	return compile([]rule{
		{pattern: remoteGh + `pr` + remoteGhOpts + `merge\b`, description: GhPrMerge},
		{pattern: remoteGh + `release` + remoteGhOpts + `(?:create|delete)\b`, description: GhRelease},
		// Separate key from GhRelease so approving create/delete does not auto-approve publishing drafts or moving tags.
		{pattern: remoteGh + `release` + remoteGhOpts + `edit\b`, description: GhReleaseEdit},
		{pattern: remoteGh + `api\b` + remoteSegment + `\s["']?(?:-X|--method)(?:\s++|=)?["']?(?:post|put|patch|delete)\b`, description: GhApiWrite},
		{pattern: remoteGh + `api\b[^;&|\n]*?\bgraphql\b[^\n]*?\bmutation\b`, description: GhApiWrite},
		// Fields imply POST on gh api unless a read method is specified. graphql handles mutations via the rule above.
		{pattern: remoteGh + `api(?!` + remoteGhOpts + `["']?graphql["']?` + remoteWordEnd + `)(?!` + remoteArgs + `\s` + apiReadMethod + `)` +
			remoteSegment + `\s(?:-[fF]|--field|--raw-field|--input)`, description: GhApiWrite},
		{pattern: cmdPos + gitAnchored + pushDryRun + pushToRepo + `(?:` + pushArg + `)*?` + defaultBranchRefspec, description: GitPushDefault},
		{pattern: cmdPos + gitAnchored + pushDryRun + gitPushArgs + `\s["']?--(?:all|mirror|branches)\b`, description: GitPushAll},
	})
})

// RemoteWrites returns unique remote repository write rule descriptions matched by command in rule order.
// Evaluates hardline variants (including stripped wrappers and carried commands) and appends ScanIncomplete on budget exhaustion.
func (r *Reader) RemoteWrites(command string) []string {
	var found []string
	l := shell.NewIn(command, r.carried)
	if l.Run(func() {
		for variant := range l.HardlineVariants(command, &floors{r: r}, nil) {
			lowered := lowerKeepingFlags(variant)
			for _, write := range remoteWrites() {
				if !slices.Contains(found, write.description) && matches(write.re, lowered) {
					found = append(found, write.description)
				}
			}
		}
	}) != nil {
		found = append(found, ScanIncomplete)
	}
	return found
}
