// Package notices decides which agent status lines a chat app shows. A DM-only warning tells its reader to run commands that are
// restricted to admins in shared chats and leaks token counts and block reasons to every member, so it is kept out of any chat that is
// not a direct one. Only complete, unmodified instances of the emitted text match, so similar or quoted text is never swallowed.
package notices

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// blocked is the warning emitted when a session is past the summarizing threshold while summarizing is paused. Its fields are the
// session's tokens, the threshold, and the phrase naming why summarizing is paused.
const blocked = "⚠ The session uses about {tokens} tokens, past the {threshold} threshold, but summarizing is paused {reason}, and the " +
	"model may stop responding. Type /compress to try now, or /new to start a new session."

// Blocked builds the warning for a session past the summarizing threshold while summarizing is paused. paused follows the word
// "paused", such as "for 5 minutes after a failed attempt". Emitters build the warning here so its wording cannot drift from the matcher.
func Blocked(tokens, threshold int, paused string) string {
	return strings.NewReplacer("{tokens}", strs.Thousands(tokens), "{threshold}", strs.Thousands(threshold), "{reason}", paused).
		Replace(blocked)
}

// count matches a count written by strs.Thousands.
const count = `(?:0|[1-9][0-9]{0,2}(?:,[0-9]{3})*)`

// fields maps template fields to the patterns their values match.
var fields = sync.OnceValue(func() map[string]string {
	return map[string]string{"{tokens}": count, "{threshold}": count, "{reason}": `[\s\S]+?`}
})

// field splits a template into literal text and fields.
var field = lazyRegexp(`\{tokens\}|\{threshold\}|\{reason\}`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// whole returns a pattern matching a complete instance of template: literal text escaped verbatim, counts canonical, the reason free.
func whole(template string) *regexp.Regexp {
	var pattern strings.Builder
	pattern.WriteString("^")
	at := 0
	named := fields()
	for _, span := range field().FindAllStringIndex(template, -1) {
		pattern.WriteString(regexp.QuoteMeta(template[at:span[0]]))
		pattern.WriteString(named[template[span[0]:span[1]]])
		at = span[1]
	}
	pattern.WriteString(regexp.QuoteMeta(template[at:]))
	pattern.WriteByte('$')
	return regexp.MustCompile(pattern.String())
}

// dmOnly lists the status lines shown only in direct chats.
var dmOnly = sync.OnceValue(func() []*regexp.Regexp { return []*regexp.Regexp{whole(blocked)} })

// directKinds lists the chat kinds that are direct chats. An unclassified source keeps the warning rather than guessing it is shared.
var directKinds = []string{"dm", "private", "direct", ""}

// Kind returns the chat kind DM-only lines are filtered on: a session every participant shares is never direct, even one its chat app
// records as a direct chat (a group direct message).
func Kind(kind string, shared bool) string {
	if shared {
		return "group"
	}
	return kind
}

// HiddenOutsideDM reports whether message is a DM-only status line and kind is not a direct chat.
func HiddenOutsideDM(kind, message string) bool {
	if slices.Contains(directKinds, strings.ToLower(strings.TrimSpace(kind))) {
		return false
	}
	return slices.ContainsFunc(dmOnly(), func(pattern *regexp.Regexp) bool { return pattern.MatchString(message) })
}

// ladder matches the empty-response retry ladder's status lines. They are buffered while a turn runs and dropped by chat apps when the
// turn ends empty: its final reply explains that, and "switching to a fallback model" would otherwise be the chat's last status even
// though the switch failed.
var ladder = lazyRegexp(`(?i)repeated\s+empty\s+responses\.\s+switching\s+to\s+a\s+fallback\s+model` +
	`|repeated\s+empty\s+responses\s+to\s+the\s+same\s+request\.\s+skipping\s+remaining\s+retries`)

// Ladder reports whether message is a line of the empty-response retry ladder.
func Ladder(message string) bool {
	return ladder().MatchString(message)
}

// Shown reports whether a chat app of kind shows the status line message. terminal marks the text of a terminal failure, which the turn's
// final reply already carries, so the status line would say it twice.
func Shown(kind, message string, terminal bool) bool {
	return strings.TrimSpace(message) != "" && !terminal && !HiddenOutsideDM(kind, message)
}
