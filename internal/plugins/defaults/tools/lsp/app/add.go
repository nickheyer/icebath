package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	lspv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Prompts for a custom server's name, command, and file extensions, then saves and selects it.
func (p *page) add() tea.Cmd {
	f := p.kit.Flow(p.hub, "Add")
	name := cards.Field{ID: "name", Label: "Name", Help: "A name for this server.", Check: p.free}
	command := cards.Field{ID: "command", Label: "Command", Help: "Command and arguments to start the server.", Check: commandLine}
	types := cards.Field{ID: "types", Label: "Types", Help: "File extensions to check, including dots and separated by commas.", Check: endings}
	return f.Ask("", []cards.Field{name}, "", func(named map[string]string) tea.Cmd {
		return f.Ask("", []cards.Field{command}, "", func(run map[string]string) tea.Cmd {
			return f.Ask("", []cards.Field{types}, "Add", func(checks map[string]string) tea.Cmd {
				request := &lspv1.AddRequest{Profile: p.profile, Name: strings.TrimSpace(named["name"]), Command: strings.TrimSpace(run["command"]),
					Types: checks["types"]}
				p.hub.Busy("Adding " + request.GetName() + "...")
				return tui.Call(p.hub, func() (*lspv1.AddResponse, error) {
					return p.service.Add(p.kit.Env.Ctx, request)
				}, func(*lspv1.AddResponse) tea.Cmd {
					p.focus = request.GetName()
					told := "Added " + request.GetName() + ". It checks " + strs.And(split(request.GetTypes())) + " files."
					return tea.Batch(f.End(), p.hub.Done(told), p.load(), p.options.Load(nil))
				})
			})
		})
	})
}

// Validates a new server name and returns an error message if invalid or already taken.
func (p *page) free(typed string) string {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "Enter a server name."
	case !config.Named(typed):
		return "Use only lowercase letters, digits, - and _."
	case p.server(typed) != nil:
		return "A server named " + typed + " already exists. Choose another name."
	}
	return ""
}

// Validates the server command line syntax.
func commandLine(typed string) string {
	words, err := strs.Shell(typed)
	switch {
	case err != nil:
		return err.Error()
	case len(words) == 0:
		return "Enter the server command."
	}
	return ""
}

// Validates that at least one file extension was entered.
func endings(typed string) string {
	if len(split(typed)) == 0 {
		return "Enter at least one extension, such as .go."
	}
	return ""
}

// Splits entered file extensions on commas, spaces, and tabs.
func split(typed string) []string {
	return strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}
