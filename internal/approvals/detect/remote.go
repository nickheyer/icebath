package detect

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
)

// Writes to a remote repository that only a person may approve when nobody is there to ask: merging a pull request, publishing, deleting
// or editing a release, writing through the GitHub API, pushing to the default branch. Each description is the key its approval is kept
// under, so an approved merge does not let a push through
const (
	GhPrMerge      = "gh pr merge (merges a pull request)"
	GhApiWrite     = "gh api write (POST/PUT/PATCH/DELETE or GraphQL mutation)"
	GhRelease      = "gh release create/delete"
	GhReleaseEdit  = "gh release edit (changes a published release)"
	GitPushDefault = "git push to main/master (default branch)"
	GitPushAll     = "git push --all/--mirror (includes the default branch)"
)

// Pieces of the remote-write rules. Every run is possessive or reads one way only, so a failed match never splits a run again and each
// rule stays linear in the length of the command
const (
	// A subcommand's own options, with one value each, before its verb: gh pr -R o/r merge
	remoteGhOpts = `(?:\s++-[^\s;&|]++(?:\s++[^\s;&|-][^\s;&|]*+)?)*?\s++`
	// The words of one command segment. A quoted string is one atom, so a quoted -f is no flag
	remoteSegment = `(?:[^;&|\n'"]|'[^']*'|"(?:[^"\\]|\\.)*")*?`
	// The same, ending at a # comment: an exemption is read only from real arguments, and a scan stopping at a # inside a word refuses
	remoteArgs = `(?:[^;&|\n'"#]|'[^']*'|"(?:[^"\\]|\\.)*")*?`
	// Where a shell word ends: a blank, a separator, a redirection, a closing parenthesis or the end
	remoteWordEnd = `(?=[\s;&|)<>]|$)`
	// A gh api method that only reads
	apiReadMethod = `(?:-X|--method)(?:\s++|=)?["']?(?:get|head)\b`
	// No real --dry-run or -n of this push follows. Quoted values, a # comment and a push option's value (-o -n) are no options, so a scan
	// that stops at them refuses the push
	pushDryRun = `(?!` + remoteArgs + `(?<!\s-o)(?<!--push-option)\s(?:--dry-run|-n)` + remoteWordEnd + `)`
	// One push argument as a shell word
	pushWord = `(?:[^\s;&|<>()'"#]|'[^']*'|"(?:[^"\\]|\\.)*")++`
	// Push options that take the next word as their value, so -o main names no branch
	pushValueOption = `(?:-o|--push-option|--repo|--receive-pack|--exec)`
	// A redirection, which the shell drops: git push origin 2>/dev/null main pushes main. A word never starts with a redirection's fd
	// number, so 2>x reads one way only
	pushRedirect = `\s*+[0-9]*+(?:&>>?|>>?&?|<<?)\s*+` + pushWord
	// A push argument that is no redirection
	pushArgWord = `(?![0-9]*+[<>])` + pushWord
	// One push argument, a value option taking its value
	pushArg = `(?:` + pushRedirect + `|\s++(?:` + pushValueOption + `\s++` + pushWord + `|(?!` + pushValueOption + `\s)` + pushArgWord + `))`
	// One push option before the repository
	pushOption = `(?:` + pushRedirect + `|\s++(?:` + pushValueOption + `\s++` + pushWord + `|(?!` + pushValueOption + `\s)(?=-)` +
		pushArgWord + `))`
	// Up to the repository: the options before the first plain word, then that word, or any arguments up to --repo's value. Every plain
	// word after it is a refspec, so git push main feature-x pushes feature-x to a remote named main
	pushToRepo = `(?:(?:` + pushOption + `)*+\s++(?!-)` + pushArgWord + `|(?:` + pushArg + `)*?\s++--repo(?:=|\s++)` + pushWord + `)`
	// A refspec whose destination is main or master: main, HEAD:main, +main, :main (a delete), refs/heads/master. feature-main and main-fix
	// are other branches
	defaultBranchRefspec = `\s++["']?\+?(?:[^\s:;&|<>'"]*+:)?(?:refs/heads/)?(?:main|master)["']?` + remoteWordEnd
)

// gh at a command position, past its -R/--repo <owner/repo> option
var remoteGh = cmdPos + `gh\b(?:\s++(?:-R|--repo)(?:\s++|=)[^\s;&|]++)*+\s++`

// The remote-write rules in upstream's order, read over lowered text whose flags keep their case
var remoteWrites = compile([]rule{
	{pattern: remoteGh + `pr` + remoteGhOpts + `merge\b`, description: GhPrMerge},
	{pattern: remoteGh + `release` + remoteGhOpts + `(?:create|delete)\b`, description: GhRelease},
	// A key of its own: an approved create or delete does not let a job publish a draft or move a release's tag
	{pattern: remoteGh + `release` + remoteGhOpts + `edit\b`, description: GhReleaseEdit},
	{pattern: remoteGh + `api\b` + remoteSegment + `\s["']?(?:-X|--method)(?:\s++|=)?["']?(?:post|put|patch|delete)\b`, description: GhApiWrite},
	{pattern: remoteGh + `api\b[^;&|\n]*?\bgraphql\b[^\n]*?\bmutation\b`, description: GhApiWrite},
	// Fields make gh api send a POST unless the method says otherwise. The graphql endpoint takes its query as a field too, so that
	// endpoint (the first word past the options, never a field's value) is left to the mutation rule
	{pattern: remoteGh + `api(?!` + remoteGhOpts + `["']?graphql["']?` + remoteWordEnd + `)(?!` + remoteArgs + `\s` + apiReadMethod + `)` +
		remoteSegment + `\s(?:-[fF]|--field|--raw-field|--input)`, description: GhApiWrite},
	{pattern: cmdPos + gitAnchored + pushDryRun + pushToRepo + `(?:` + pushArg + `)*?` + defaultBranchRefspec, description: GitPushDefault},
	{pattern: cmdPos + gitAnchored + pushDryRun + gitPushArgs + `\s["']?--(?:all|mirror|branches)\b`, description: GitPushAll},
})

// Every remote repository write the command makes, in the order the rules find them, each once: each needs its own approval, so an approved
// merge does not let `gh pr merge 1 && git push origin main` push. The command is read as the hardline floor reads it, wrappers peeled and
// carried commands followed (`timeout 5 gh pr merge 1`, `sh -c "git push origin main"`). A command too complex to read to the end adds
// ScanIncomplete, which counts as a write
func (r *Reader) RemoteWrites(command string) []string {
	var found []string
	l := shell.New(command)
	if l.Run(func() {
		for variant := range l.HardlineVariants(command, &floors{r: r}, nil) {
			lowered := lowerKeepingFlags(variant)
			for _, write := range remoteWrites {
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
