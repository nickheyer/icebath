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

// usage is the /uninstall argument syntax.
const usage = "[program|everything|data] [@profile ...]"

type commands struct {
	uninstall *uninstall.Uninstall
}

func Register(registry *slash.Slash, un *uninstall.Uninstall) {
	registry.Register(commands{uninstall: un})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "uninstall", Usage: usage, Help: "Show what an uninstall would remove", Run: c.run}}
}

// run answers with the uninstall plan for the given scope on the server's computer, as text. A terminal opens the Uninstall screen
// for /uninstall instead, so this answers sessions without a terminal and chat apps. It removes nothing: an uninstall ends the chat
// connections before its account could reach them, and chat users talk to the agent without owning the computer, so the uninstall itself
// runs in an icebath terminal, where the user types the computer's name. A chat user limited to some commands gets a refusal.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	if call.Commands != nil {
		return "", errors.New("/uninstall is not available in this chat. Run it in an icebath terminal on this computer.")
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
		return slash.Answered("", given.Wrong(fmt.Sprintf("%s is not an uninstall mode or a @profile.", word)))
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

// help returns the /uninstall syntax and what each argument does.
func help() string {
	var b strings.Builder
	b.WriteString("/uninstall " + usage + "\n")
	b.WriteString("Lists what an uninstall would stop, remove and keep. Nothing is removed.\n")
	for _, mode := range uninstall.Modes {
		b.WriteString("  " + string(mode) + ": " + mode.About() + "\n")
	}
	b.WriteString("  @profile: a profile to remove. Default: every profile.\n")
	b.WriteString("To uninstall, open /uninstall in an icebath terminal on this computer.")
	return b.String()
}

// said returns the plan as text: what it stops, removes and keeps, each kept item with its reason, then where the uninstall runs.
func said(plan uninstall.Plan) string {
	computer := cmp.Or(plan.Computer, "this computer")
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
	fmt.Fprintf(&b, "\nTo uninstall, open /uninstall in an icebath terminal on %s and type %s to confirm.", computer, plan.Confirm)
	return b.String()
}
