package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// previewRows caps how many sample rows a confirmation lists before summarizing the remainder.
const previewRows = 15

// maintain runs a store maintenance task and prints progress lines, returning any failure.
func (r *run) maintain(request *sessionsv1.MaintainRequest) error {
	_, err := r.task(request)
	return err
}

// task streams a maintenance task for this command's profile, printing progress lines and reporting whether any work was needed.
func (r *run) task(request *sessionsv1.MaintainRequest) (bool, error) {
	stream, err := r.service.Maintain(r.ctx(), request)
	if err != nil {
		return false, err
	}
	defer stream.Close()
	for {
		response, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return false, sessions.ErrCut
		}
		if err != nil {
			return false, err
		}
		// Sanitize store lines before printing because they can include stored IDs, titles, or paths.
		line := term.SanitizeDisplay(response.GetLine())
		if response.GetFailed() {
			if response.GetHeld() {
				return false, errors.New(line + "\nPass --force to run anyway.")
			}
			return false, errors.New(line)
		}
		if line != "" {
			r.say(line, response.GetTone())
		}
		if response.GetDone() {
			return response.GetUnneeded(), nil
		}
	}
}

// said wraps a session service failure with a sanitized user-facing message while preserving the original error for Unwrap.
type said struct {
	text  string
	cause error
}

func (s *said) Error() string { return s.text }

func (s *said) Unwrap() error { return s.cause }

// refused returns the user-facing error for a failed delete, adding a --force hint on store lock contention.
func refused(ctx context.Context, err error) error {
	if _, ok := fault.Refused(err); !ok && connect.CodeOf(err) == connect.CodeAborted {
		return &said{text: term.SanitizeDisplay(rpcerr.Reason(ctx, err)) + "\nPass --force to delete them anyway.", cause: err}
	}
	return reason(ctx, err)
}

// reason formats a non-delete session service failure as a sanitized sentence.
func reason(ctx context.Context, err error) error {
	return told(ctx, err, nil)
}

// told formats a session mutation failure as a sanitized sentence via sessions.Told, attaching clearing hints for deletes.
func told(ctx context.Context, err error, clearing *sessions.Clearing) error {
	return &said{text: strs.Sentence(term.SanitizeDisplay(sessions.Told(lang.Of(ctx), err, clearing))), cause: err}
}

// clearing builds delete recovery hints showing how to stop an active reply, clear queued messages, or discard a lost turn.
func clearing(session *sessionsv1.Session) *sessions.Clearing {
	id, on := plain(session.GetId()), ""
	if name := plain(session.GetProfile()); name != "" && name != profile.Default {
		on = "-p " + name + " "
	}
	return &sessions.Clearing{
		Busy: "Open it with icebath " + on + "-r " + id + " to stop its reply or clear queued messages, then delete it again.",
		Lost: "Run icebath " + on + "sessions discard " + id + " to mark its lost turn as handled, then delete it again.",
	}
}

// previewRow formats a sanitized summary table row for a prune or archive preview.
func previewRow(s *sessionsv1.Session) []string {
	model := plain(s.GetModel())
	if at := strings.LastIndex(model, "/"); at >= 0 {
		model = model[at+1:]
	}
	return []string{ID(s), shown(s.GetUpdated()), From(s), model, strs.Number(float64(s.GetMessages())), Title(s)}
}

func addPrune(parent *cobra.Command, at func(*cobra.Command) *run) {
	var f filters
	var includeArchived, includePinned, force bool
	command := &cobra.Command{Use: "prune", Short: "Delete old sessions",
		Long: "Deletes ended sessions in the profile that match the filters after showing a preview and asking. With no filter, prune deletes " +
			"sessions older than 90 days; with a filter, sessions match regardless of age. Archived and pinned sessions are skipped unless " +
			"explicitly included. " + sessions.MomentHelp,
		Example: "  icebath sessions prune --dry-run\n  icebath sessions prune --older-than 30 --source telegram\n" +
			"  icebath sessions prune --title scratch --yes",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			filter, err := f.build("90")
			if err != nil {
				return err
			}
			filter.IncludeArchived, filter.IncludePinned = includeArchived, includePinned
			preview, err := r.service.Prune(r.ctx(), &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
			if err != nil {
				return reason(r.ctx(), err)
			}
			return r.confirmBulk(&f, filter, preview.GetSessions(), int(preview.GetPinned()), int(preview.GetOwned()), true, func() error {
				done, err := r.service.Prune(r.ctx(), &sessionsv1.PruneRequest{Filter: filter, Force: force})
				if err != nil {
					return refused(r.ctx(), err)
				}
				r.printf("✓ Deleted %s.", strs.Count(int(done.GetDeleted()), "session"))
				if skipped := len(done.GetSkipped()); skipped > 0 {
					r.printf("Skipped %s with an active turn or queued work.", strs.Count(skipped, "conversation"))
				}
				if done.GetStoppedEarly() {
					r.print("Another writer had the session store busy, so the prune stopped early. Run it again to delete remaining sessions.")
				}
				return nil
			})
		}}
	f.bind(command, "Only sessions older than this time, such as 30 for 30 days, 5h or a date")
	command.Flags().BoolVar(&includeArchived, "include-archived", false, "Also delete archived sessions")
	command.Flags().BoolVar(&includePinned, "include-pinned", false, "Also delete pinned sessions")
	command.Flags().BoolVar(&force, "force", false, "Run even while another icebath process uses the session store (can stall active agents)")
	parent.AddCommand(command)
}

// confirmBulk displays matching sessions for prune or archive, prompts for confirmation, and runs apply.
func (r *run) confirmBulk(f *filters, filter *sessionsv1.Filter, matches []*sessionsv1.Session, pinned, open int, prune bool, apply func() error) error {
	verb := "archived"
	if prune {
		verb = "deleted"
	}
	if pinned > 0 && !filter.GetIncludePinned() {
		tail := "Unpin them first with icebath sessions unpin <session_ids...> to include them."
		if prune {
			tail = "Pass --include-pinned to delete them anyway, or unpin them first with icebath sessions unpin <session_ids...>."
		}
		r.printf("%s too, and remains skipped because it is pinned. %s", strs.Agreeing(pinned, "pinned session", "matches", "match"), tail)
	}
	if open > 0 {
		if prune {
			r.printf("%s too, and remains skipped while active in a terminal or server.", strs.Agreeing(open, "running session", "matches", "match"))
		} else {
			r.printf("%s too, and remains skipped while active in a terminal or server. Add --include-open to archive active sessions too.",
				strs.Agreeing(open, "running session", "matches", "match"))
		}
	}
	if len(matches) == 0 {
		r.printf("No session matches %s.", describe(filter))
		return nil
	}
	spanText := fmt.Sprintf("last used between %s and %s", shown(matches[0].GetUpdated()), shown(matches[len(matches)-1].GetUpdated()))
	if f.dryRun || !f.yes {
		r.printf("Filters: %s.", describe(filter))
		r.printf("%s, %s:", strs.Agreeing(len(matches), "session", "matches", "match"), spanText)
		limit := previewRows
		if f.dryRun {
			limit = len(matches)
		}
		var table [][]string
		for _, s := range matches[:min(limit, len(matches))] {
			table = append(table, previewRow(s))
		}
		cli.NewConsole(r.cmd).Table([]string{"ID", "Last used", "Source", "Model", "Messages", "Title"}, table)
		if len(matches) > limit {
			r.printf("  And %s more.", strs.Number(float64(len(matches)-limit)))
		}
	}
	if f.dryRun {
		r.printf("Nothing was %s because --dry-run was passed.", verb)
		return nil
	}
	if !f.yes {
		question := fmt.Sprintf("Archive these %s? Their history is preserved and can be restored later. [y/N] ", strs.Count(len(matches), "session"))
		if prune {
			question = fmt.Sprintf("Delete these %s? Their history cannot be recovered. [y/N] ", strs.Count(len(matches), "session"))
		}
		ok, err := r.confirm(question, "Nothing was "+verb+".", "--yes")
		if err != nil || !ok {
			return err
		}
	}
	return apply()
}

func addArchive(parent *cobra.Command, at func(*cobra.Command) *run) {
	var f filters
	var includeOpen bool
	command := &cobra.Command{Use: "archive", Short: "Archive sessions matching filters",
		Long: "Archives ended sessions matching the filters after showing a preview and asking. Archived sessions are hidden from lists " +
			"but preserved and can be restored; nothing is deleted. " + sessions.MomentHelp,
		Example: "  icebath sessions archive --older-than 14 --dry-run",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			filter, err := f.build("")
			if err != nil {
				return err
			}
			if !f.any() || f.set("older-than") && len(filterFlagsSet(&f)) == 1 {
				return errors.New("archive requires a filter besides --older-than so it cannot archive all ended sessions at once. Add one such as " +
					"--newer-than 5h, --source cli, or --title codex.")
			}
			filter.IncludeOwned = includeOpen
			preview, err := r.service.Archive(r.ctx(), &sessionsv1.ArchiveRequest{Filter: filter, DryRun: true})
			if err != nil {
				return reason(r.ctx(), err)
			}
			return r.confirmBulk(&f, filter, preview.GetSessions(), int(preview.GetPinned()), int(preview.GetOwned()), false, func() error {
				done, err := r.service.Archive(r.ctx(), &sessionsv1.ArchiveRequest{Filter: filter})
				if err != nil {
					return reason(r.ctx(), err)
				}
				r.printf("✓ Archived %s. They are hidden from lists and can be restored later.",
					strs.Count(int(done.GetArchived()), "session"))
				return nil
			})
		}}
	f.bind(command, "Only sessions older than this time, such as 30 for 30 days, 5h or a date")
	command.Flags().BoolVar(&includeOpen, "include-open", false, "Also archive sessions currently active in a terminal or server")
	parent.AddCommand(command)
}

func filterFlagsSet(f *filters) []string {
	var out []string
	for _, name := range filterFlags {
		if f.set(name) {
			out = append(out, name)
		}
	}
	return out
}

func addOptimize(parent *cobra.Command, at func(*cobra.Command) *run) {
	var force bool
	command := &cobra.Command{Use: "optimize", Short: "Free disk space in the session store",
		Long: "Compacts the search index and session database to free disk space without modifying sessions or messages.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE, Force: force})
		}}
	command.Flags().BoolVar(&force, "force", false, "Run even while another icebath process uses the session store (can stall active agents)")
	parent.AddCommand(command)
}

func addCleanMarkers(parent *cobra.Command, at func(*cobra.Command) *run) {
	var dryRun, noBackup bool
	command := &cobra.Command{Use: "clean-markers", Short: "Clear tool markers saved as reply text",
		Long: "Some local models save a bare marker such as [memory] as reply text instead of actual prose. clean-markers clears that " +
			"text in place after backing up the database, without changing anything else including tool calls.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, DryRun: dryRun, Backup: !noBackup})
		}}
	command.Flags().BoolVar(&dryRun, "dry-run", false, "Only count the replies that would change")
	command.Flags().BoolVar(&noBackup, "no-backup", false, "Skip creating a database backup before modifying the store")
	parent.AddCommand(command)
}

func addOptimizeStorage(parent *cobra.Command, at func(*cobra.Command) *run) {
	var noVacuum, yes, force bool
	command := &cobra.Command{Use: "optimize-storage", Short: "Rebuild the search index in less space",
		Long: "Rebuilds the session store search index from messages in a smaller layout, then compacts the database. optimize-storage also " +
			"repairs missing, damaged, or incomplete indexes without modifying any session or message. It refuses to run while another " +
			"icebath process uses the store, and can be interrupted and re-run safely.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE_STORAGE, NoVacuum: noVacuum, Force: force, DryRun: true}
			unneeded, err := r.task(request)
			if err != nil || unneeded {
				return err
			}
			if !yes {
				ok, err := r.confirm("Rebuild the search index now? [y/N] ", "Nothing changed.", "--yes")
				if err != nil || !ok {
					return err
				}
			}
			request.DryRun = false
			return r.maintain(request)
		}}
	command.Flags().BoolVar(&noVacuum, "no-vacuum", false, "Skip compacting the database afterward, leaving reclaimed space in the file")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Proceed without prompting about disk space")
	command.Flags().BoolVar(&force, "force", false, "Run even while another icebath process uses the session store")
	parent.AddCommand(command)
}

func addRepair(parent *cobra.Command, at func(*cobra.Command) *run) {
	var checkOnly, noBackup, force bool
	command := &cobra.Command{Use: "repair", Short: "Repair a damaged session store",
		Long: "Repairs a damaged session database schema, such as \"table messages_fts already exists\" errors that cause session lists " +
			"to return empty. repair creates a backup first, preserves all sessions and messages, and rebuilds the search index when needed.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: checkOnly, Backup: !noBackup,
				Force: force})
		}}
	command.Flags().BoolVar(&checkOnly, "check-only", false, "Only report whether the database opens cleanly without modifying it")
	command.Flags().BoolVar(&noBackup, "no-backup", false, "Skip creating a database backup before repairing")
	command.Flags().BoolVar(&force, "force", false, "Proceed when the process check fails, after stopping other processes manually")
	parent.AddCommand(command)
}

func addJournalMode(parent *cobra.Command, at func(*cobra.Command) *run) {
	var path string
	var force bool
	command := &cobra.Command{Use: "set-journal-mode <delete|wal>", Short: "Switch the session store journal mode",
		Long: "Switches the session database between wal and delete journal modes. icebath does not leave wal mode automatically at " +
			"startup because another process may still have uncommitted changes in the journal, so configuring delete mode in settings " +
			"cannot update an existing wal store. Stop every other icebath process first; set-journal-mode refuses to run while any " +
			"process has the file open, then switches the mode and verifies the result.",
		Example: "  icebath sessions set-journal-mode delete",
		Args:    cobra.ExactArgs(1), ValidArgs: []string{"delete", "wal"}, RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "delete" && args[0] != "wal" {
				return fmt.Errorf("set-journal-mode accepts delete or wal, not “%s”.", plain(args[0]))
			}
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: args[0], Path: full(path), Force: force})
		}}
	command.Flags().StringVar(&path, "db", "", "Another icebath SQLite file to switch instead of the session database")
	command.Flags().BoolVar(&force, "force", false, "Proceed when the process check fails, after stopping other processes manually")
	parent.AddCommand(command)
}

func addRecover(parent *cobra.Command, at func(*cobra.Command) *run) {
	var source, output, workDir, report string
	var inspectOnly, allowPartial bool
	var chunk int
	command := &cobra.Command{Use: "recover", Short: "Recover sessions from a damaged store into a new one",
		Long: "Recovers readable data from a damaged session database into a new database without modifying the damaged one. recover " +
			"copies the database and its journal files before opening anything, reconstructs sessions and messages in the new database, " +
			"and rebuilds the search index. icebath never replaces the existing database automatically.",
		Example: "  icebath sessions recover --source sessions.db --output recovered.db\n  icebath sessions recover --source sessions.db --inspect-only",
		Args:    cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if !inspectOnly && output == "" {
				return errors.New("recover requires --output unless --inspect-only is set.")
			}
			if !fsx.Exists(full(source)) {
				return fmt.Errorf("Source file not found: %s.", term.SanitizeDisplay(source))
			}
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: full(source), Output: full(output),
				CheckOnly: inspectOnly, WorkDir: full(workDir), ChunkSize: int32(chunk), AllowPartial: allowPartial, Report: full(report)})
		}}
	command.Flags().StringVar(&source, "source", "", "Damaged session database or backup to read")
	command.MarkFlagRequired("source")
	command.Flags().StringVar(&output, "output", "", "Output database path (required unless --inspect-only)")
	command.Flags().BoolVar(&inspectOnly, "inspect-only", false, "Report readable tables without creating a database")
	command.Flags().StringVar(&workDir, "work-dir", "", "Working directory for temporary source copies (default: output directory)")
	command.Flags().IntVar(&chunk, "chunk-size", 1000, "Rows saved per batch")
	command.Flags().BoolVar(&allowPartial, "allow-partial", false, "Continue past damaged rows and report skipped ranges")
	command.Flags().StringVar(&report, "report", "", "JSON report path (default: <output>.recovery.json)")
	parent.AddCommand(command)
}
