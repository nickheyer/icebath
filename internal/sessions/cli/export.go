package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

func addExport(parent *cobra.Command, at func(*cobra.Command) *run) {
	var f filters
	var format, only, sessionID, lineage string
	var upload, public, noRedact, redactFlag, deleteAfter, force bool
	command := &cobra.Command{Use: "export [OUTPUT]", Short: "Save sessions to a file",
		Long: "Writes the profile's sessions to OUTPUT, a file or a folder, or to standard output for -. With no OUTPUT they go to the profile's " +
			"exports folder. With --session-id, export writes one session, with filters the sessions that match, and with neither every " +
			"session. Filtered exports include pinned and archived sessions, so they back up everything a matching prune could delete. " +
			sessions.MomentHelp + "\n\n" +
			"trace writes the agent trace format for the Hugging Face Agent Trace Viewer and trajectory the ShareGPT turns training tools " +
			"read, and --upload sends the given session, or the newest match, to your Hugging Face dataset with HF_TOKEN from this " +
			"shell or from the profile. trace and trajectory always hide secrets unless you pass --no-redact. The other formats hide them only " +
			"with --redact.",
		Example: "  icebath sessions export backup.jsonl\n  icebath sessions export --session-id 3f2a9c --format md\n" +
			"  icebath sessions export old.jsonl --older-than 90",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			request := &sessionsv1.SaveRequest{Format: format, Session: sessionID, Prompts: only != "",
				Redact: redactFlag, Raw: noRedact, Lineage: lineage == "logical", Upload: upload, Public: public, DeleteAfter: deleteAfter,
				Force: force, DryRun: f.dryRun}
			// The server gets this shell's token only for an upload. When this shell has no token, the server uses the profile's token
			if upload {
				request.Token = export.Token(os.Getenv)
			}
			if len(args) == 1 {
				request.Output = full(args[0])
			}
			if !slices.Contains(export.Formats, format) {
				return fmt.Errorf("--format takes %s, not “%s”.", strs.Or(export.Formats), format)
			}
			if only != "" && only != "user-prompts" {
				return fmt.Errorf("--only takes user-prompts, not “%s”.", only)
			}
			if lineage != "single" && lineage != "logical" {
				return fmt.Errorf("--lineage takes single or logical, not “%s”.", lineage)
			}
			if deleteAfter && !f.yes {
				return errors.New("--delete-after-verified needs --yes too.")
			}
			if (format == export.FormatMD || format == export.FormatQMD) && sessionID == "" && !f.any() {
				return errors.New("A Markdown or QMD export of many sessions needs a filter. Pass --session-id, or a filter such as " +
					"--older-than 90 or --source telegram.")
			}
			if f.any() {
				filter, err := f.build("")
				if err != nil {
					return err
				}
				filter.IncludeArchived, filter.IncludePinned = true, true
				request.Filter = filter
			}
			return r.save(request)
		}}
	command.Flags().StringVar(&format, "format", "jsonl", "File format: "+strs.Or(export.Formats))
	command.Flags().BoolVar(&upload, "upload", false, "With trace or trajectory, upload to your Hugging Face dataset instead of a file")
	command.Flags().BoolVar(&public, "public", false, "With --upload, make the dataset public instead of private")
	command.Flags().BoolVar(&noRedact, "no-redact", false, "With trace or trajectory, keep secrets in, only after you checked the sessions")
	command.Flags().StringVar(&only, "only", "", "Export only part of each session: user-prompts for your messages")
	command.Flags().StringVar(&sessionID, "session-id", "", "Session to export, by id, the unique start of one or its title")
	f.bind(command, "Only sessions older than this time, such as 30 for 30 days, 5h or a date")
	command.Flags().BoolVar(&redactFlag, "redact", false, "Hide API keys, tokens and passwords in the file")
	command.Flags().StringVar(&lineage, "lineage", "single", "With md or qmd: single, or logical to include the sessions it continues")
	command.Flags().BoolVar(&deleteAfter, "delete-after-verified", false, "With md or qmd, delete the one exported session once checked, needs --yes")
	command.Flags().BoolVar(&force, "force", false, "With md or qmd, replace an export file that is there")
	parent.AddCommand(command)
}

// Runs the save on the server and prints what it sends back: its lines, the data itself when the output is -, and a table for a dry
// run
func (r *run) save(request *sessionsv1.SaveRequest) error {
	stream, err := r.service.Save(r.ctx(), request)
	if err != nil {
		return reason(r.ctx(), err)
	}
	defer stream.Close()
	for {
		response, err := stream.Receive()
		// A line from the export can carry a stored id, title or path, so it is made safe to print first. The data itself is the
		// requested file, so it goes out unchanged
		line := term.SanitizeDisplay(response.GetLine())
		switch {
		case errors.Is(err, io.EOF):
			return sessions.ErrCut
		case err != nil:
			return reason(r.ctx(), err)
		case response.GetFailed():
			return errors.New(line)
		case len(response.GetData()) > 0:
			if _, err := r.cmd.OutOrStdout().Write(response.GetData()); err != nil {
				return err
			}
		case len(response.GetMatches()) > 0:
			r.preview(request, response.GetMatches())
		case line != "":
			r.say(line, response.GetTone())
		}
		if response.GetDone() {
			return nil
		}
	}
}

// Prints the result for a dry run: how many sessions match, the session or filters in the request, and a table listing them
func (r *run) preview(request *sessionsv1.SaveRequest, list []*sessionsv1.Session) {
	what := "with no filters set, so every session"
	switch {
	case request.GetSession() != "":
		what = "the session “" + plain(request.GetSession()) + "”"
	case request.GetFilter() != nil:
		what = "which match " + describe(request.GetFilter())
	}
	r.printf("Would export %s, %s. Nothing was written, because you passed --dry-run.", strs.Count(len(list), "session"), what)
	var table [][]string
	for _, s := range list[:min(100, len(list))] {
		table = append(table, []string{ID(s), From(s)})
	}
	cli.NewConsole(r.cmd).Table([]string{"ID", "Source"}, table)
	if len(list) > 100 {
		r.printf("  And %s more.", strs.Number(float64(len(list)-100)))
	}
}
