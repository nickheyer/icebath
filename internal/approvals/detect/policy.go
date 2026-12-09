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

// Flags that pick the profile, which read the word after them as their value whatever the launch registers, and are taken out of the
// command line from anywhere before --
var profileFlags = []string{"-p", "--profile"}

const (
	// A profile picked between config and set or before the key, as -p work or --profile=work
	profileOption = `(?:(?:-p|--profile)[ \t]+[^\s]++|--profile=[^\s]++)`
	// One shell word made of bare, single quoted and double quoted runs
	shellWord = `(?:[^\s'"]++|'[^']*+'|"[^"]*+")*+`
)

// Pattern of icebath's own command line rewriting the approval policy: icebath config set or unset of an approvals key, so it asks as a
// write of config.yaml by the file tools does. It is anchored to the invocation: VAR=value words, the program, its global options,
// config, set or unset, their options and the key, so a read of the text, as in grep -r 'icebath config set' docs, stays clean. The
// global options in valueFlags read the word after them as their value, as the launch takes them, and so do -p and --profile; any other
// option is a bare word or --flag=value. Every option run is atomic, so a long run fails in linear time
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

// Compiled rule of icebath config set or unset of an approval setting at a command position, reading past the launch flags that take a
// value, and -p and --profile. With no flags it still reads past those two and every bare or --flag=value option
func PolicyRule(flags []launch.Flag) *regexp2.Regexp {
	var valued []string
	for _, flag := range flags {
		if flag.Value != "" {
			valued = append(valued, flag.Names...)
		}
	}
	return regexp2.MustCompile(dialect(cmdPos+PolicyPattern(valued)), regexp2.IgnoreCase|regexp2.Singleline)
}
