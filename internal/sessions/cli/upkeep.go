package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	picked "github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Rows a confirmation previews before the rest are counted
const previewRows = 15

// Runs a maintenance task on the store, printing its progress, failing with its last line when it fails
func (r *run) maintain(request *sessionsv1.MaintainRequest) error {
	_, err := r.task(request)
	return err
}

// Runs a maintenance task for the profile -p picked, printing the lines it reports; whether it found nothing to do
func (r *run) task(request *sessionsv1.MaintainRequest) (bool, error) {
	request.Profile = picked.Picked(r.ctx())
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
		if response.GetFailed() {
			if response.GetHeld() {
				return false, errors.New(response.GetLine() + "\nTo run it anyway at that risk, pass --force.")
			}
			return false, errors.New(response.GetLine())
		}
		if response.GetLine() != "" {
			r.say(response.GetLine(), response.GetTone())
		}
		if response.GetDone() {
			return response.GetUnneeded(), nil
		}
	}
}

// Failure of a delete as the person reads it, with the way past a refusal of other processes holding the store
func refused(err error) error {
	if connect.CodeOf(err) == connect.CodeAborted {
		return errors.New(tui.Reason(err) + "\nTo delete them anyway at that risk, pass --force.")
	}
	return errors.New(strs.Sentence(tui.Reason(err)))
}

// Row of a session in a prune or archive preview
func previewRow(s *sessionsv1.Session) []string {
	model := s.GetModel()
	if at := strings.LastIndex(model, "/"); at >= 0 {
		model = model[at+1:]
	}
	return []string{s.GetId(), shown(s.GetUpdated()), cmp.Or(s.GetSource(), "Unknown"), cmp.Or(model, "Unknown"), strs.Number(float64(s.GetMessages())),
		cmp.Or(s.GetTitle(), "Untitled")}
}

func addPrune(parent *cobra.Command, at func(*cobra.Command) *run) {
	var f filters
	var includeArchived, includePinned, force bool
	command := &cobra.Command{Use: "prune", Short: "Delete old sessions",
		Long: "Deletes the ended sessions of the profile that match the filters, after showing them and asking. With no filter, prune deletes " +
			"sessions older than 90 days. With any filter, sessions of every age can match. Archived and pinned sessions stay unless you " +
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
				return errors.New(strs.Sentence(tui.Reason(err)))
			}
			return r.confirmBulk(&f, filter, preview.GetSessions(), int(preview.GetPinned()), int(preview.GetOpen()), true, func() error {
				done, err := r.service.Prune(r.ctx(), &sessionsv1.PruneRequest{Filter: filter, Force: force})
				if err != nil {
					return refused(err)
				}
				r.printf("✓ Deleted %s.", strs.Count(int(done.GetDeleted()), "session"))
				if done.GetBusy() > 0 {
					r.printf("Skipped %s in the middle of a reply or of being summarized.", strs.Count(int(done.GetBusy()), "session"))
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
			r.printf("%s too, and they stay because prune only deletes ended sessions. Delete one yourself with icebath sessions delete "+
				"<session_id>.", strs.Agreeing(open, "open session", "matches", "match"))
		} else {
			r.printf("%s too, and they stay because they are still open. Add --include-open to archive them too.",
				strs.Agreeing(open, "open session", "matches", "match"))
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
			filter.IncludeOpen = includeOpen
			preview, err := r.service.Archive(r.ctx(), &sessionsv1.ArchiveRequest{Filter: filter, DryRun: true})
			if err != nil {
				return errors.New(strs.Sentence(tui.Reason(err)))
			}
			return r.confirmBulk(&f, filter, preview.GetSessions(), int(preview.GetPinned()), int(preview.GetOpen()), false, func() error {
				done, err := r.service.Archive(r.ctx(), &sessionsv1.ArchiveRequest{Filter: filter})
				if err != nil {
					return errors.New(strs.Sentence(tui.Reason(err)))
				}
				r.printf("✓ Archived %s. They are hidden from lists and kept whole, and you can bring them back.",
					strs.Count(int(done.GetArchived()), "session"))
				return nil
			})
		}}
	f.bind(command, "Only sessions older than this time, such as 30 for 30 days, 5h or a date")
	command.Flags().BoolVar(&includeOpen, "include-open", false, "Also archive sessions that never ended")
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
		Long: "Some local models save a bare marker such as [memory] as the text of a reply instead of real text. clean-markers clears that " +
			"text once, in place, after backing up the database. Nothing else in those replies changes, the tool calls included.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_CLEAN_MARKERS, DryRun: dryRun, Backup: !noBackup,
				Profile: picked.Picked(cmd.Context())})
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
	command := &cobra.Command{Use: "repair", Short: "Repair a damaged session store so sessions show again",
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
	command := &cobra.Command{Use: "set-journal-mode <delete|wal>", Short: "Switch the journal mode of the session store",
		Long: "Switches the session database between the wal and delete journal modes. icebath never leaves wal on its own at startup, " +
			"because another process may still have changes in the journal. So a journal mode of delete in the settings cannot change a " +
			"store that is already wal. Stop every other icebath first. set-journal-mode refuses while any process holds the file, then " +
			"switches the mode and checks the result.",
		Example: "  icebath sessions set-journal-mode delete",
		Args:    cobra.ExactArgs(1), ValidArgs: []string{"delete", "wal"}, RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "delete" && args[0] != "wal" {
				return fmt.Errorf("set-journal-mode takes delete or wal, not “%s”.", args[0])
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
	command := &cobra.Command{Use: "recover", Short: "Rescue the sessions of a damaged store into a new one",
		Long: "Rescues what can be read from a damaged session database into a new database, without changing the damaged one. recover copies " +
			"the database and its journal files before it opens anything. recover rebuilds the sessions and messages in the new database and " +
			"makes the search index again. icebath never swaps the new database in for you.",
		Example: "  icebath sessions recover --source sessions.db --output recovered.db\n  icebath sessions recover --source sessions.db --inspect-only",
		Args:    cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if !inspectOnly && output == "" {
				return errors.New("recover needs --output, unless you pass --inspect-only.")
			}
			if !fsx.Exists(full(source)) {
				return fmt.Errorf("There is no file at %s to recover from.", source)
			}
			return at(cmd).maintain(&sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: full(source), Output: full(output),
				CheckOnly: inspectOnly, WorkDir: full(workDir), ChunkSize: int32(chunk), AllowPartial: allowPartial, Report: full(report)})
		}}
	command.Flags().StringVar(&source, "source", "", "Damaged session database or backup to read")
	command.MarkFlagRequired("source")
	command.Flags().StringVar(&output, "output", "", "Path of the new database to write, needed unless --inspect-only")
	command.Flags().BoolVar(&inspectOnly, "inspect-only", false, "Only report which tables can be read, without writing a new database")
	command.Flags().StringVar(&workDir, "work-dir", "", "Folder for the temporary copy of the source, instead of beside the output")
	command.Flags().IntVar(&chunk, "chunk-size", 1000, "Rows saved in each batch")
	command.Flags().BoolVar(&allowPartial, "allow-partial", false, "Rescue what it can past damaged rows, noting every range it skips")
	command.Flags().StringVar(&report, "report", "", "Path of the JSON report, instead of the output's name with .recovery.json")
	parent.AddCommand(command)
}
