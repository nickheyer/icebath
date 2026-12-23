package sessions

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Words of a /resume argument: browse words that only list, flags that widen the listing, and words that start a search.
var (
	pickBrowse = []string{"list", "ls", "browse"}
	pickSearch = []string{"search", "find"}
)

// PickAsk is a parsed /resume argument.
type PickAsk struct {
	// All widens the listing past this chat to every session of the profile.
	All bool
	// Full keeps sessions without a title, which a listing leaves out by default.
	Full bool
	// Target is a number from the listing, a session ID, or a title; empty asks for the listing.
	Target string
	// Searching reports that the rest of the argument is a search, and Search holds its terms (possibly none).
	Searching bool
	Search    string
}

// ParsePick parses a /resume argument. "all" and "full" (with or without "--") and the browse words "list", "ls" and "browse" count only
// before the first other word, so a title containing them is not misread; "search" or "find" makes the rest of the argument a search.
func ParsePick(argument string) PickAsk {
	var ask PickAsk
	words := strings.Fields(argument)
	for i, word := range words {
		lower := strings.ToLower(word)
		switch {
		case slices.Contains(pickBrowse, lower):
			continue
		case lower == "all" || lower == "--all":
			ask.All = true
			continue
		case lower == "full" || lower == "--full":
			ask.Full = true
			continue
		case slices.Contains(pickSearch, lower):
			ask.Searching, ask.Search = true, strings.Join(words[i+1:], " ")
			return ask
		}
		ask.Target = strings.Join(words[i:], " ")
		return ask
	}
	return ask
}

// Picked is one row of an interactive session listing.
type Picked struct {
	Session *sessionsv1.Session
	// Current marks the session the asking chat or window is on.
	Current bool
}

// Pickable filters rows, newest first, for an interactive listing of at most limit rows. The current session is left out unless
// withCurrent is set, and is then marked; sessions without a title are left out unless ask.Full is set or the listing is a search, where an
// ID match may be the only handle a session has.
func Pickable(rows []*sessionsv1.Session, current string, ask PickAsk, withCurrent bool, limit int) []Picked {
	var out []Picked
	for _, session := range rows {
		here := current != "" && session.GetId() == current
		switch {
		case here && !withCurrent:
			continue
		case !here && !ask.Full && !ask.Searching && strings.TrimSpace(session.GetTitle()) == "":
			continue
		}
		out = append(out, Picked{Session: session, Current: here})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// PickFilter returns the listing filter for an interactive session listing of profile: rows of source unless ask.All widens it, matching
// ask's search ordered by recent activity, with subagent sessions joining when the profile shows them and the listing names no source.
// The filter asks for four times limit rows so the title rule of Pickable still leaves a full page.
func PickFilter(cfg *config.Config, profile, source string, ask PickAsk, limit int) *sessionsv1.Filter {
	filter := &sessionsv1.Filter{Profile: profile, Limit: int32(max(limit*4, limit)), Search: strings.TrimSpace(ask.Search)}
	if !ask.All {
		filter.Source = source
	}
	if filter.GetSource() == "" && cfg != nil && cfg.GetBool(sessionsconfig.ShowSubagents) {
		filter.IncludeChildren = true
	}
	return filter
}

// PickFormat controls how a session listing renders for a chat app.
type PickFormat struct {
	// Title heads the listing; empty uses "Sessions".
	Title string
	// Sources shows each session's source next to its title.
	Sources bool
	// Notice adds a line above the footer, such as why a requested widening was declined.
	Notice string
	// Command is the command plus the listing's flag words that, with a number, picks a row; empty means numbers cannot re-run the
	// listing (a search), so the footer offers titles and IDs instead.
	Command string
}

// FormatPicks renders rows as a compact Markdown list for chat apps. Rows other than the current session are numbered in order, and the
// command with a number picks one; the current session is listed with a bullet and no number.
func FormatPicks(rows []Picked, format PickFormat) string {
	if len(rows) == 0 {
		return strings.Join(slices.DeleteFunc([]string{"No sessions found.", format.Notice}, func(line string) bool { return line == "" }), "\n")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\n", cmp.Or(format.Title, "Sessions"))
	numbered := 0
	for _, row := range rows {
		session := row.Session
		marker := "•"
		if !row.Current {
			numbered++
			marker = fmt.Sprintf("%d.", numbered)
		}
		title := strs.Line(cmp.Or(strings.TrimSpace(session.GetTitle()), "untitled"))
		fmt.Fprintf(&b, "%s **%s**", marker, markdownPlain(title))
		if row.Current {
			b.WriteString(" (current)")
		}
		if source := strings.TrimSpace(session.GetSource()); format.Sources && source != "" {
			fmt.Fprintf(&b, " `%s`", source)
		}
		fmt.Fprintf(&b, " · `%s`", session.GetId())
		if preview := strs.Head(strs.Line(session.GetPreview()), 40); preview != "" {
			fmt.Fprintf(&b, " · _%s_", markdownPlain(preview))
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	if format.Notice != "" {
		b.WriteString(format.Notice + "\n")
	}
	if format.Command != "" {
		fmt.Fprintf(&b, "Use %s <number> to switch to a session, or give its title or ID.\n", format.Command)
	} else {
		b.WriteString("Give a session's title or ID to switch to it.\n")
	}
	b.WriteString("Add full to include untitled sessions, or search <words> to find one.")
	return b.String()
}

// markdownPlain escapes the characters that would turn stored text into Markdown formatting.
func markdownPlain(text string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "`", "'", "[", `\[`, "]", `\]`).Replace(text)
}
