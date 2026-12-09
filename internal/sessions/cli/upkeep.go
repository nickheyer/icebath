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

// Count of rows a confirmation lists before it only counts the rest
const previewRows = 15

// Runs a maintenance task on the store, printing its progress, failing with its last line when it fails
func (r *run) maintain(request *sessionsv1.MaintainRequest) error {
	_, err := r.task(request)
	return err
}

// Runs a maintenance task for this command's profile and prints each line it reports. Returns whether the task found nothing to do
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
		// A line from the store can carry a stored id, title or path, so it is made safe to print first
		line := term.SanitizeDisplay(response.GetLine())
		if response.GetFailed() {
			if response.GetHeld() {
				return false, errors.New(line + "\nTo run it anyway at that risk, pass --force.")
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

// said is a failure from the session service in the user's words. Error gives those words, and Unwrap gives the failure itself, so the
// command line can still find a server that went away or a refused password under it and say so.
type said struct {
	text  string
	cause error
}

func (s *said) Error() string { return s.text }

func (s *said) Unwrap() error { return s.cause }

// refused returns the error for a failed delete in the user's words. A refusal says what sessions.Told says. When other processes keep
// the store busy without refusing the delete, it also says how to delete anyway
func refused(ctx context.Context, err error) error {
	if _, ok := fault.Refused(err); !ok && connect.CodeOf(err) == connect.CodeAborted {
		return &said{text: term.SanitizeDisplay(rpcerr.Reason(ctx, err)) + "\nTo delete them anyway at that risk, pass --force.", cause: err}
	}
	return reason(ctx, err)
}

// reason returns a failure from the session service in the user's words as a sentence, as told words it for a change that is no delete.
func reason(ctx context.Context, err error) error {
	return told(ctx, err, nil)
}

// told returns the failure of a change of a session in the user's words as a sentence, as sessions.Told words it, with clearing for a
// delete. The service can quote a stored id, title or path in its words, so term.SanitizeDisplay removes every escape sequence and control
// character from them first.
func told(ctx context.Context, err error, clearing *sessions.Clearing) error {
	return &said{text: strs.Sentence(term.SanitizeDisplay(sessions.Told(lang.Of(ctx), err, clearing))), cause: err}
}

// clearing returns what the command line adds when work in the session holds up its delete: how to open the session to stop its reply
// or clear the messages waiting in it, and how to discard its lost turn. A session on a profile other than the default names it with -p
func clearing(session *sessionsv1.Session) *sessions.Clearing {
	id, on := plain(session.GetId()), ""
	if name := plain(session.GetProfile()); name != "" && name != profile.Default {
		on = "-p " + name + " "
	}
	return &sessions.Clearing{
		Busy: "Open it with icebath " + on + "-r " + id + " to stop its reply or clear the messages waiting in it, then delete it again.",
		Lost: "Run icebath " + on + "sessions discard " + id + " to mark its lost turn as handled, then delete it again.",
	}
}

// previewRow returns the table row for a session in a prune or archive preview. Each stored field is one line that is safe to print.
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
		Long: "Deletes the profile's ended sessions that match the filters, after showing them and asking. With no filter, prune deletes " +
			"sessions older than 90 days. With a filter, sessions can match at any age. Archived and pinned sessions stay unless you " +
			"include them. " + sessions.MomentHelp,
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
					r.printf("Skipped %s that a turn or queued work holds.", strs.Count(skipped, "conversation"))
				}
				if done.GetStoppedEarly() {
					r.print("Another writer kept the session store busy, so the prune stopped early. Run it again to delete the rest.")
				}
				return nil
			})
		}}
	f.bind(command, "Only sessions older than this time, such as 30 for 30 days, 5h or a date")
	command.Flags().BoolVar(&includeArchived, "include-archived", false, "Also delete archived sessions")
	command.Flags().BoolVar(&includePinned, "include-pinned", false, "Also delete pinned sessions")
	command.Flags().BoolVar(&force, "force", false, "Run while another icebath holds the session store, which can stall every agent")
	parent.AddCommand(command)
}

// Shows what a bulk prune or archive matches, then asks and runs it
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
		r.printf("%s too, and they stay because they are pinned. %s", strs.Agreeing(pinned, "pinned session", "matches", "match"), tail)
	}
	if open > 0 {
		if prune {
			r.printf("%s too. They stay because a terminal or the server runs them now.", strs.Agreeing(open, "running session", "matches", "match"))
		} else {
			r.printf("%s too. They stay because a terminal or the server runs them now. Add --include-open to archive them too.",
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
		r.printf("Nothing was %s, because you passed --dry-run.", verb)
		return nil
	}
	if !f.yes {
		question := fmt.Sprintf("Archive these %s? They stay kept, and you can bring them back. [y/N] ", strs.Count(len(matches), "session"))
		if prune {
			question = fmt.Sprintf("Delete these %s? Their history can't be brought back. [y/N] ", strs.Count(len(matches), "session"))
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
	command := &cobra.Command{Use: "archive", Short: "Archive the sessions that match filters",
		Long: "Archives the ended sessions that match the filters, after showing them and asking. An archived session is hidden from " +
			"lists but kept, and you can bring it back. Nothing is deleted. " + sessions.MomentHelp,
		Example: "  icebath sessions archive --older-than 14 --dry-run",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			filter, err := f.build("")
			if err != nil {
				return err
			}
			if !f.any() || f.set("older-than") && len(filterFlagsSet(&f)) == 1 {
				return errors.New("archive needs a filter besides --older-than, so it never archives every ended session. Add one such as " +
					"--newer-than 5h, --source cli or --title codex.")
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
				r.printf("✓ Archived %s. They are hidden from lists, and you can restore them.",
					strs.Count(int(done.GetArchived()), "session"))
				return nil
			})
		}}
	f.bind(command, "Only sessions older than this time, such as 30 for 30 days, 5h or a date")
	command.Flags().BoolVar(&includeOpen, "include-open", false, "Also archive sessions a terminal or the server runs now")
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
		Long: "Tidies the search index and compacts the session database to free disk space. No session or message changes.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE, Force: force})
		}}
	command.Flags().BoolVar(&force, "force", false, "Run while another icebath holds the session store, which can stall every agent")
	parent.AddCommand(command)
}

func addCleanMarkers(parent *cobra.Command, at func(*cobra.Command) *run) {
	var dryRun, noBackup bool
	command := &cobra.Command{Use: "clean-markers", Short: "Clear tool markers saved as reply text",
		Long: "Some local models save a bare marker such as [memory] as the reply text instead of real text. clean-markers clears that " +
			"text once, in place, after backing up the database. Nothing else in those replies changes, including the tool calls.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, DryRun: dryRun, Backup: !noBackup})
		}}
	command.Flags().BoolVar(&dryRun, "dry-run", false, "Only count the replies that would change")
	command.Flags().BoolVar(&noBackup, "no-backup", false, "Skip the backup of the database taken before the change")
	parent.AddCommand(command)
}

func addOptimizeStorage(parent *cobra.Command, at func(*cobra.Command) *run) {
	var noVacuum, yes, force bool
	command := &cobra.Command{Use: "optimize-storage", Short: "Rebuild the search index in less space",
		Long: "Builds the search index of the session store again from the messages, in a smaller layout, then compacts the database. " +
			"optimize-storage also mends an index that is missing, damaged or half built. Only the search index changes, never a session or " +
			"message. optimize-storage " +
			"refuses while another icebath holds the store, and you can stop it and run it again safely.",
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
	command.Flags().BoolVar(&noVacuum, "no-vacuum", false, "Skip compacting the database at the end, so the freed space stays in the file")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Go ahead without asking about disk space")
	command.Flags().BoolVar(&force, "force", false, "Run even while another icebath holds the session store")
	parent.AddCommand(command)
}

func addRepair(parent *cobra.Command, at func(*cobra.Command) *run) {
	var checkOnly, noBackup, force bool
	command := &cobra.Command{Use: "repair", Short: "Repair a damaged session store",
		Long: "Mends a session database whose layout is damaged, such as one that says table messages_fts already exists, which makes " +
			"session lists come back empty. repair backs the database up first, keeps every session and message and rebuilds the search " +
			"index when needed.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: checkOnly, Backup: !noBackup,
				Force: force})
		}}
	command.Flags().BoolVar(&checkOnly, "check-only", false, "Only report whether the database opens cleanly, without changing it")
	command.Flags().BoolVar(&noBackup, "no-backup", false, "Skip the backup of the database taken before the repair")
	command.Flags().BoolVar(&force, "force", false, "Go on when the check for other processes fails, after you stopped them yourself")
	parent.AddCommand(command)
}

func addJournalMode(parent *cobra.Command, at func(*cobra.Command) *run) {
	var path string
	var force bool
	command := &cobra.Command{Use: "set-journal-mode <delete|wal>", Short: "Switch the session store's journal mode",
		Long: "Switches the session database between the wal and delete journal modes. icebath never leaves wal on its own at startup, " +
			"because another process may still have changes in the journal. So a journal mode of delete in the settings cannot change a " +
			"store that is already wal. Stop every other icebath first. set-journal-mode refuses while any process holds the file, then " +
			"switches the mode and checks the result.",
		Example: "  icebath sessions set-journal-mode delete",
		Args:    cobra.ExactArgs(1), ValidArgs: []string{"delete", "wal"}, RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "delete" && args[0] != "wal" {
				return fmt.Errorf("set-journal-mode takes delete or wal, not “%s”.", plain(args[0]))
			}
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: args[0], Path: full(path), Force: force})
		}}
	command.Flags().StringVar(&path, "db", "", "Another icebath SQLite file to switch, instead of the session database")
	command.Flags().BoolVar(&force, "force", false, "Go on when the check for other processes fails, after you stopped them yourself")
	parent.AddCommand(command)
}

func addRecover(parent *cobra.Command, at func(*cobra.Command) *run) {
	var source, output, workDir, report string
	var inspectOnly, allowPartial bool
	var chunk int
	command := &cobra.Command{Use: "recover", Short: "Recover sessions from a damaged store into a new one",
		Long: "Rescues what can be read from a damaged session database into a new database, without changing the damaged one. recover copies " +
			"the database and its journal files before it opens anything. recover rebuilds the sessions and messages in the new database and " +
			"makes the search index again. icebath never swaps the new database in for you.",
		Example: "  icebath sessions recover --source sessions.db --output recovered.db\n  icebath sessions recover --source sessions.db --inspect-only",
		Args:    cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if !inspectOnly && output == "" {
				return errors.New("recover needs --output, unless you pass --inspect-only.")
			}
			if !fsx.Exists(full(source)) {
				return fmt.Errorf("There is no file at %s to recover from.", term.SanitizeDisplay(source))
			}
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: full(source), Output: full(output),
				CheckOnly: inspectOnly, WorkDir: full(workDir), ChunkSize: int32(chunk), AllowPartial: allowPartial, Report: full(report)})
		}}
	command.Flags().StringVar(&source, "source", "", "Damaged session database or backup to read")
	command.MarkFlagRequired("source")
	command.Flags().StringVar(&output, "output", "", "Output database path (required unless --inspect-only)")
	command.Flags().BoolVar(&inspectOnly, "inspect-only", false, "Report readable tables without creating a database")
	command.Flags().StringVar(&workDir, "work-dir", "", "Working folder for a temporary source copy (default: the output folder)")
	command.Flags().IntVar(&chunk, "chunk-size", 1000, "Rows saved in each batch")
	command.Flags().BoolVar(&allowPartial, "allow-partial", false, "Continue past damaged rows and report skipped ranges")
	command.Flags().StringVar(&report, "report", "", "JSON report path (default: the output path plus .recovery.json)")
	parent.AddCommand(command)
}
