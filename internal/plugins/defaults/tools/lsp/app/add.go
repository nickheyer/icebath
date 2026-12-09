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

// add adds a user-defined server in three steps with one question each: the server name, the command that starts the server, and the
// file types it checks. icebath saves nothing until the last step succeeds. The page then selects the new server and shows a note with
// the server name and file types.
func (p *page) add() tea.Cmd {
	f := p.kit.Flow(p.hub, "Add")
	name := cards.Field{ID: "name", Label: "Name", Help: "A name for this server.", Check: p.free}
	command := cards.Field{ID: "command", Label: "Command", Help: "The command that starts it, with its arguments.", Check: commandLine}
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

// free returns what is wrong with a name typed for a new server, or an empty string when the name is free to use.
func (p *page) free(typed string) string {
	typed = strings.TrimSpace(typed)
	switch {
	case typed == "":
		return "Give the server a name."
	case !config.Named(typed):
		return "Use only lowercase letters, digits, - and _."
	case p.server(typed) != nil:
		return "There is a server called " + typed + " already. Give yours another name."
	}
	return ""
}

// commandLine returns what is wrong with a command line typed for a server, or an empty string when the line splits into words.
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

// endings returns what is wrong with the file types typed for a server, or an empty string when the text has at least one type.
func endings(typed string) string {
	if len(split(typed)) == 0 {
		return "Enter at least one extension, such as .go."
	}
	return ""
}

// split returns the typed file types, separated by commas, spaces or tabs.
func split(typed string) []string {
	return strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}
