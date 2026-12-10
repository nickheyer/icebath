package detect

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/dlclark/regexp2/v2"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
)

// Built-in profile flags that always consume a separate value token before --.
var profileFlags = []string{"-p", "--profile"}

const (
	// Profile option between config and set/unset or before the setting key.
	profileOption = `(?:(?:-p|--profile)[ \t]+[^\s]++|--profile=[^\s]++)`
	// Single shell word composed of unquoted, single-quoted, or double-quoted spans.
	shellWord = `(?:[^\s'"]++|'[^']*+'|"[^"]*+")*+`
)

// PolicyPattern returns a linear-time pattern matching icebath config set/unset commands targeting approval settings.
// valueFlags lists global CLI flags that consume a separate argument before the subcommand.
func PolicyPattern(valueFlags []string) string {
	names := slices.DeleteFunc(slices.Concat(profileFlags, valueFlags), func(name string) bool { return name == "" })
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	names = slices.Compact(names)
	for i, name := range names {
		names[i] = regexp.QuoteMeta(name)
	}
	return `(?>(?:\w++=` + shellWord + `[ \t]+)*)` +
		`(?:(?:[a-z]:)?[^\s:]*?/)?icebath(?:\.exe|\.cmd|\.bat|\.ps1)?\b` +
		`(?>(?:[ \t]+(?:(?:` + strings.Join(names, "|") + `)[ \t]+[^\s]++|--?[\w-]++(?:=[^\s]++)?))*)` +
		`[ \t]+config(?>(?:[ \t]+` + profileOption + `)*)` +
		`[ \t]+(?:set|unset)\b[ \t]*` +
		`(?>(?:(?:` + profileOption + `|--?[\w-]++)[ \t]+)*)` +
		`["']?` + regexp.QuoteMeta(approvalsconfig.Key) + `(?:\.[\w.-]++)*\b`
}

// PolicyRule compiles a command-position rule matching icebath config set/unset for approval settings.
func PolicyRule(flags []launch.Flag) *regexp2.Regexp {
	var valued []string
	for _, flag := range flags {
		if flag.Value != "" {
			valued = append(valued, flag.Names...)
		}
	}
	return regexp2.MustCompile(dialect(cmdPos+PolicyPattern(valued)), regexp2.IgnoreCase|regexp2.Singleline)
}
