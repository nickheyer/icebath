package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /uninstall takes
const usage = "[program|everything|data] [@profile …]"

type commands struct {
	uninstall *uninstall.Uninstall
}

func Register(registry *slash.Slash, un *uninstall.Uninstall) {
	registry.Register(commands{uninstall: un})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "uninstall", Usage: usage, Help: "See what removing icebath from this computer would remove", Run: c.run}}
}

// What an uninstall of the words would stop, remove and leave on the computer the server runs on: the dry run, as text. A terminal opens
// the Uninstall screen for /uninstall instead, so this answers the sessions run without one and the chat apps. It removes nothing: an
// uninstall ends the connections the chat apps run on before its account could reach them, and the people a chat app lets in talk to the
// agent rather than own the computer, so the removal is done in a terminal of icebath, where the person types the computer's name. A person
// a chat app limits to some of its commands is not told what the computer holds
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	if call.Commands != nil {
		return "", errors.New("Uninstall is for whoever owns this computer, so this chat does not offer it. Open /uninstall in a terminal of " +
			"icebath on this computer.")
	}
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("uninstall", usage, strs.Sentence(err.Error())))
	}
	given, err := slash.Parse("uninstall", "", usage, slash.Options{}, call.Argument, words)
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
		return slash.Answered("", given.Wrong(fmt.Sprintf("%s is no way to uninstall and no @profile.", word)))
	}
	if scope.Mode != uninstall.Keep && len(scope.Profiles) == 0 {
		scope.All = true
	}
	plan, err := c.uninstall.Plan(ctx, scope)
	if err != nil {
		return "", err
	}
	return said(plan), nil
}

// What /uninstall takes and does
func help() string {
	var b strings.Builder
	b.WriteString("/uninstall " + usage + "\n")
	b.WriteString("Lists what removing icebath from this computer would stop, remove and leave, removing nothing.\n")
	for _, mode := range uninstall.Modes {
		b.WriteString("  " + string(mode) + ": " + mode.About() + "\n")
	}
	b.WriteString("  @profile: a profile whose data goes, every profile when none is named\n")
	b.WriteString("To uninstall, open /uninstall in a terminal of icebath on this computer.")
	return b.String()
}

// The plan as text: what stops, what goes and what stays with why, then where the uninstall is done
func said(plan uninstall.Plan) string {
	computer := cmp.Or(plan.Computer, "this computer")
	var b strings.Builder
	fmt.Fprintf(&b, "Uninstall from %s, %s: what it would do. Nothing was removed.\n", computer, strs.Lower(plan.Scope.Mode.Title()))
	groups := []struct {
		title string
		take  func(uninstall.Item) bool
	}{
		{"Stops", func(it uninstall.Item) bool { return it.Goes && it.Runs }},
		{"Removes", func(it uninstall.Item) bool { return it.Goes && !it.Runs }},
		{"Leaves", func(it uninstall.Item) bool { return !it.Goes }},
	}
	for _, group := range groups {
		var lines []string
		for _, it := range plan.Items {
			if !group.take(it) {
				continue
			}
			line := "- " + it.Title + ": " + it.Where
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
	fmt.Fprintf(&b, "\nTo uninstall, open /uninstall in a terminal of icebath on %s, which asks you to type %s to confirm.", computer, plan.Confirm)
	return b.String()
}
