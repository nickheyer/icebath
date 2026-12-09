package cli

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Limit on the conversations listed from other agents
const importListed = 25

func addImport(parent *cobra.Command, at func(*cobra.Command) *run) {
	var from string
	command := &cobra.Command{Use: "import [path]", Short: "Import a session from another coding agent",
		Long: "Copies a conversation from another coding agent on the server's computer into icebath, so you can resume it from the sessions " +
			"screen. Give its file path, or omit it to pick from a list. icebath only reads those files and never changes them.",
		Example: "  icebath sessions import\n  icebath sessions import --from codex",
		Args:    cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			listed, err := r.service.Importers(r.ctx(), &sessionsv1.ImportersRequest{})
			if err != nil {
				return reason(r.ctx(), err)
			}
			importers := listed.GetImporters()
			names := make([]string, len(importers))
			for i, importer := range importers {
				names[i] = importer.GetName()
			}
			from = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(from)), "@")
			if from != "" && !slices.Contains(names, from) {
				return fmt.Errorf("--from takes %s, not “%s”.", strs.Or(names), from)
			}
			if len(args) == 1 {
				return r.adopt(full(args[0]), from)
			}
			path, name, err := r.pick(importers, from)
			if err != nil || path == "" {
				return err
			}
			return r.adopt(path, name)
		}}
	command.Flags().StringVar(&from, "from", "", "Agent to import from (default: every supported agent)")
	parent.AddCommand(command)
}

// Lists the latest conversations from the named agent, or from every agent, newest first, and asks the user to pick one by its number.
// Gives the path and the agent name, or empty texts when the user cancels
func (r *run) pick(importers []*sessionsv1.Importer, name string) (string, string, error) {
	type found struct {
		conversation *sessionsv1.Importable
		importer     *sessionsv1.Importer
	}
	var all []found
	var labels []string
	var asked []*sessionsv1.Importer
	for _, importer := range importers {
		if name != "" && name != importer.GetName() {
			continue
		}
		labels = append(labels, importer.GetTitle())
		asked = append(asked, importer)
		listed, err := r.service.Importable(r.ctx(), &sessionsv1.ImportableRequest{Importer: importer.GetName(), Limit: importListed})
		if err != nil {
			return "", "", reason(r.ctx(), err)
		}
		for _, conversation := range listed.GetSessions() {
			all = append(all, found{conversation: conversation, importer: importer})
		}
	}
	label := strs.Or(labels)
	slices.SortFunc(all, func(a, b found) int {
		return b.conversation.GetModified().AsTime().Compare(a.conversation.GetModified().AsTime())
	})
	all = all[:min(importListed, len(all))]
	if len(all) == 0 {
		for _, importer := range asked {
			r.printf("There are no %s sessions %s.", importer.GetTitle(), sessions.Kept(importer))
		}
		return "", "", nil
	}
	r.printf("%s sessions, newest first:", label)
	var table [][]string
	for i, f := range all {
		c := f.conversation
		// The title, the folder and the file name come from a file written by another agent, so each is made safe to print
		where := ""
		if c.GetDirectory() != "" {
			where = plain(filepath.Base(c.GetDirectory()))
		}
		title := cmp.Or(plain(c.GetTitle()), plain(strings.TrimSuffix(filepath.Base(c.GetPath()), filepath.Ext(c.GetPath()))))
		table = append(table, []string{strs.Number(float64(i + 1)), c.GetModified().AsTime().Local().Format("2006-01-02 15:04"), f.importer.GetTitle(),
			strs.Clip(title, 60), where, strs.Number(float64(c.GetMessages()))})
	}
	cli.NewConsole(r.cmd).Table([]string{"Number", "Changed", "From", "Title", "Folder", "Messages"}, table)
	if !term.IsTerminal(os.Stdin.Fd()) {
		r.print("There is no terminal for the picker. Give the file path instead:\n  icebath sessions import [path]\n")
		return "", "", nil
	}
	fmt.Fprintf(r.cmd.OutOrStdout(), "Session to import, from 1 to %s, or press enter to cancel: ", strs.Number(float64(len(all))))
	line, _ := bufio.NewReader(r.cmd.InOrStdin()).ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return "", "", nil
	}
	var choice int
	if _, err := fmt.Sscanf(line, "%d", &choice); err != nil || choice < 1 || choice > len(all) {
		r.print("“" + line + "” is not a number from 1 to " + strs.Number(float64(len(all))) + ", so nothing was imported.")
		return "", "", nil
	}
	f := all[choice-1]
	return f.conversation.GetPath(), f.importer.GetName(), nil
}

// Imports the conversation in the file as a new session in the profile, noting its origin, unless the profile imported it before. Then
// prints how to continue it in the profile that keeps it. When the server can't tell from the path which agent made it, the user picks
// the agent first
func (r *run) adopt(path, importer string) error {
	adopted, err := r.service.Adopt(r.ctx(), &sessionsv1.AdoptRequest{Path: path, Importer: importer})
	if err != nil {
		return reason(r.ctx(), err)
	}
	if choices := adopted.GetChoices(); len(choices) > 0 {
		return r.which(path, choices)
	}
	command := "icebath"
	if on := adopted.GetProfile(); on != "" && on != client.WindowOf(r.ctx()).Profile() {
		command += " -p " + on
	}
	// An imported session keeps the id from the transcript when no other session has it, so the id is made safe to print
	id := plain(adopted.GetSessionId())
	if adopted.GetBefore() {
		r.printf("✓ This %s session was imported already, as %s.", adopted.GetTitle(), id)
	} else {
		r.printf("✓ Imported the %s session as %s.", adopted.GetTitle(), id)
	}
	r.printf("  Continue it with %s --resume %s.", command, id)
	return nil
}

// Asks the user which agent made the file, listing where each agent keeps its sessions, then imports the file for the agent picked.
// Without a terminal for the choice, it lists the agents in a table and returns an error asking for --from
func (r *run) which(path string, choices []*sessionsv1.Importer) error {
	items := make([]string, len(choices))
	names := make([]string, len(choices))
	for i, choice := range choices {
		items[i] = choice.GetTitle() + ", which keeps its sessions " + sessions.Kept(choice)
		names[i] = choice.GetName()
	}
	console := cli.NewConsole(r.cmd)
	r.print("icebath can't tell from the path which agent made the session.")
	if !console.Interactive() {
		var table [][]string
		for i, choice := range choices {
			folder := ""
			if choice.GetFolder() != "" {
				folder = fsx.Tilde(choice.GetFolder())
			}
			table = append(table, []string{names[i], choice.GetTitle(), folder})
		}
		console.Table([]string{"Name", "Agent", "Folder"}, table)
		return fmt.Errorf("There is no terminal to pick in. Add --from with %s.", strs.Or(names))
	}
	i, ok := console.Choose("Which agent made it?", items)
	if !ok {
		r.print("Nothing was imported.")
		return nil
	}
	return r.adopt(path, names[i])
}
