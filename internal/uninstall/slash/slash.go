package slash

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	uninstallserver "github.com/lotekrelay/icebath/v2/internal/uninstall/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage defines the /uninstall argument syntax.
const usage = "[program|everything|data] [@profile ...] [--confirm <word>]"

type commands struct {
	uninstall *uninstall.Uninstall
}

func Register(registry *slash.Slash, un *uninstall.Uninstall) {
	registry.Register(commands{uninstall: un})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "uninstall", Usage: usage, Help: "Remove icebath or profile data from the server's computer",
		Sessionless: true, Run: c.run,
		// An uninstall removes the server a chat talks to, so a chat gets neither its plan nor the uninstall.
		Who: []slash.Who{{Callers: slash.Clients, Because: "removes icebath from the server's computer"}}}}
}

// run answers /uninstall: the plan of the scope the words name, which the window's next /uninstall with --confirm carries out.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("uninstall", usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse("uninstall", "", usage, slash.Options{Values: "confirm"}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	scope := uninstall.Scope{Mode: uninstall.Keep}
	for _, word := range given.Words {
		if slash.Helping(word) {
			return help(), nil
		}
		if mode, ok := uninstall.ModeOf(word); ok {
			scope.Mode = mode
			continue
		}
		if name, ok := strings.CutPrefix(word, "@"); ok && name != "" {
			scope.Profiles = append(scope.Profiles, name)
			continue
		}
		return slash.Answered("", given.Wrong(fmt.Sprintf("%s is not an uninstall mode or a @profile.", word)))
	}
	if scope.Mode != uninstall.Keep && len(scope.Profiles) == 0 {
		scope.All = true
	}
	// The plan is remembered for this window, and a confirmed uninstall runs only the plan this window was shown last.
	asking := uninstall.Asking(ctx, uninstallserver.Caller(ctx, 0, 0))
	if !given.Has("confirm") {
		plan, err := c.uninstall.Review(asking, scope)
		if err != nil {
			return "", err
		}
		return said(plan, strings.Join(given.Words, " ")), nil
	}
	// Held as UninstallService.Run holds the same uninstall.
	if err := server.Demand(ctx, server.CanLower, "/uninstall"); err != nil {
		return "", err
	}
	account, err := c.uninstall.Run(asking, scope, given.Value("confirm"), func(uninstall.Step) {})
	if err != nil {
		return "", err
	}
	return accounted(account), nil
}

// help returns the /uninstall command usage and mode descriptions.
func help() string {
	var b strings.Builder
	b.WriteString("/uninstall " + usage + "\n")
	b.WriteString("Lists what an uninstall from the server's computer would stop, remove and keep, and removes nothing. Send the same " +
		"words again with --confirm and the word the list names to carry it out.\n")
	for _, mode := range uninstall.Modes {
		b.WriteString("  " + string(mode) + ": " + mode.About() + "\n")
	}
	b.WriteString("  @profile: a profile to remove. Default: every profile.")
	return b.String()
}

// said formats the uninstall plan as plain text, ending with how to carry it out. words are the words that named the scope.
func said(plan uninstall.Plan, words string) string {
	computer := cmp.Or(plan.Computer, "the server's computer")
	var b strings.Builder
	fmt.Fprintf(&b, "Uninstall plan for %s: %s. Nothing was removed.\n", computer, plan.Scope.Mode.Title())
	groups := []struct {
		title string
		take  func(uninstall.Item) bool
	}{
		{"Stops", func(it uninstall.Item) bool { return it.Goes && it.Runs }},
		{"Removes", func(it uninstall.Item) bool { return it.Goes && !it.Runs }},
		{"Keeps", func(it uninstall.Item) bool { return !it.Goes }},
	}
	for _, group := range groups {
		var lines []string
		for _, it := range plan.Items {
			if !group.take(it) {
				continue
			}
			line := "- " + it.Title
			if it.Where != "" {
				line += ": " + it.Where
			}
			if !it.Goes {
				line += ". " + it.Kept
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			continue
		}
		b.WriteString("\n" + group.title + ":\n" + strings.Join(lines, "\n") + "\n")
	}
	fmt.Fprintf(&b, "\nTo uninstall from %s, send %s within the hour.", computer,
		strings.Join(strings.Fields("/uninstall "+words+" --confirm "+plan.Confirm), " "))
	return b.String()
}

// accounted formats what an uninstall did as plain text.
func accounted(account uninstall.Account) string {
	var b strings.Builder
	b.WriteString("Uninstall finished: " + account.Scope.Mode.Title() + ".\n")
	for _, done := range account.Done {
		line := "- " + string(done.Outcome) + ": " + done.Title
		if done.Where != "" {
			line += ": " + done.Where
		}
		if done.Why != "" {
			line += ". " + done.Why
		}
		b.WriteString(line + "\n")
	}
	if account.Later != "" {
		b.WriteString("What stays locked is removed once the server stops, and the cleanup writes its log to " + account.Later + ".\n")
	}
	for _, note := range account.Notes {
		b.WriteString(note + "\n")
	}
	if account.Ends {
		b.WriteString("The icebath server stops now.\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
