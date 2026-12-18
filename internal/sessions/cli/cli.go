package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	xterm "github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// App runs the interactive app for the resumed session in ctx, or starts a new session.
type App func(ctx context.Context, conn *connect.Client) error

// Commands groups the sessions command and its subcommands.
type Commands struct {
	app    App
	picker Picker
}

// New creates a Commands instance for app with a default numbered Picker.
func New(app App) *Commands {
	return &Commands{app: app, picker: numbered{}}
}

// Picking configures the Picker used by browse. When the picker cannot render, browse falls back to a numbered list.
func (c *Commands) Picking(picker Picker) {
	c.picker = picker
}

// opensApp marks a command that can open the app on a session it picks.
const opensApp = "opens-app"

// Opens reports whether words, with launch flags already taken, run a sessions command that can open the app on a session it picks. It
// runs nothing, so a process knows before it starts any work whether it may become a window.
func (c *Commands) Opens(words []string) bool {
	if cli.Helped(words) {
		return false
	}
	root := &cobra.Command{Use: "icebath"}
	root.AddCommand(c.Commands(nil)...)
	found, _, err := root.Find(words)
	return err == nil && found.Annotations[opensApp] != ""
}

func Register(host *cli.CLI, commands *Commands) {
	host.Register(commands)
}

// run stores per-invocation CLI state and service clients.
type run struct {
	cmd     *cobra.Command
	service sessionsv1connect.SessionServiceClient
	conn    *connect.Client
	app     App
	picker  Picker
}

func (r *run) ctx() context.Context { return r.cmd.Context() }

func (r *run) print(text string) {
	fmt.Fprintln(r.cmd.OutOrStdout(), text)
}

// say prints a task line prefixed by a status mark (✓, ⚠, or ✗) after any leading indentation.
func (r *run) say(line string, tone sessionsv1.Tone) {
	mark := map[sessionsv1.Tone]string{sessionsv1.Tone_TONE_GOOD: "✓ ", sessionsv1.Tone_TONE_WARN: "⚠ ", sessionsv1.Tone_TONE_BAD: "✗ "}[tone]
	body := strings.TrimLeft(line, " ")
	r.print(line[:len(line)-len(body)] + mark + body)
}

func (r *run) printf(format string, args ...any) {
	fmt.Fprintf(r.cmd.OutOrStdout(), format+"\n", args...)
}

// printJSON prints jsonx output so non-ASCII and control characters emit as \u escapes and stored control codes cannot affect the terminal.
func (r *run) printJSON(data []byte, err error) error {
	if err != nil {
		return err
	}
	r.print(string(data))
	return nil
}

func (c *Commands) Commands(conn *connect.Client) []*cobra.Command {
	service := sessionsv1connect.NewSessionServiceClient(conn)
	at := func(cmd *cobra.Command) *run {
		return &run{cmd: cmd, service: service, conn: conn, app: c.app, picker: c.picker}
	}
	group := &cobra.Command{
		Use:     "sessions",
		GroupID: cli.GroupSessions,
		Short:   "List, rename, export, and maintain sessions",
		Long:    "A session stores your conversation and history with the agent. Use these commands to find, rename, export, archive, delete, and maintain sessions.",
		Args:    cobra.NoArgs,
	}
	for _, add := range []func(*cobra.Command, func(*cobra.Command) *run){
		addList, addSearch, addExport, addDelete, addPrune, addArchive, addOptimize, addCleanMarkers, addOptimizeStorage, addRepair, addJournalMode,
		addRepairPrompts, addRefreshPrompts, addRecover, addStats, addRename, addDiscard, addPins, addBrowse, addImport,
	} {
		add(group, at)
	}
	return []*cobra.Command{group}
}

// addSearch registers the sessions search subcommand.
func addSearch(parent *cobra.Command, at func(*cobra.Command) *run) {
	var limit int
	var oldest bool
	search := &cobra.Command{Use: "search <words...>", Short: "Search session messages",
		Long: "Searches message text across stored sessions and prints each match with its session ID, timestamp, role, and surrounding " +
			"snippet. With -p, searches only that profile's sessions. Continue a match from the Sessions screen or with icebath -r <id>.",
		Example: "  icebath sessions search login bug\n  icebath sessions search --limit 5 \"rate limit\"",
		Args:    cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			order := "newest"
			if oldest {
				order = "oldest"
			}
			response, err := r.service.Search(r.ctx(), &sessionsv1.SearchRequest{Query: strings.Join(args, " "), Limit: int32(limit), Sort: order})
			if err != nil {
				return err
			}
			hits := response.GetHits()
			if len(hits) == 0 {
				r.print("No messages match that query.")
				return nil
			}
			c := cli.NewConsole(cmd)
			for i, hit := range hits {
				if i > 0 {
					r.print("")
				}
				who := map[sessionsv1.Role]string{sessionsv1.Role_ROLE_USER: "You", sessionsv1.Role_ROLE_ASSISTANT: "The agent",
					sessionsv1.Role_ROLE_SYSTEM: "The system"}[hit.GetRole()]
				if hit.GetRole() == sessionsv1.Role_ROLE_TOOL {
					who = "Tool"
					if tool := plain(hit.GetToolName()); tool != "" {
						who = "Tool " + tool
					}
				}
				r.print(c.Paint(plain(hit.GetSessionId()), cli.Bold) + c.Paint("  "+shown(hit.GetTime())+" · "+strs.Filled(who, "Message"), cli.Dim))
				// Store snippets wrap matches in >>> and <<<. Replace them with NUL and SOH only after plain strips existing NUL/SOH bytes.
				snippet := plain(hit.GetSnippet())
				snippet = strings.ReplaceAll(strings.ReplaceAll(snippet, ">>>", "\x00"), "<<<", "\x01")
				var line strings.Builder
				for _, part := range strings.SplitAfter(snippet, "\x01") {
					before, match, marked := strings.Cut(strings.TrimSuffix(part, "\x01"), "\x00")
					line.WriteString(before)
					if marked {
						line.WriteString(c.Paint(match, cli.Bold))
					}
				}
				r.print("  " + line.String())
			}
			return nil
		}}
	search.Flags().IntVar(&limit, "limit", 20, "Maximum number of matches to print")
	search.Flags().BoolVar(&oldest, "oldest", false, "Print oldest matches first")
	parent.AddCommand(search)
}

// notFound returns a sanitized error when no session matches the given ID or unique prefix.
func notFound(raw string) error {
	return fmt.Errorf("Session %s not found. Run icebath sessions list to view existing sessions.", plain(raw))
}

// facts prints key-value pairs with values aligned to the widest label.
func (r *run) facts(pairs [][2]string) {
	width := 0
	for _, pair := range pairs {
		width = max(width, cli.Width(pair[0])+1)
	}
	for _, pair := range pairs {
		r.print(cli.Pad(pair[0]+":", width) + "  " + pair[1])
	}
}

// named formats a session reference for messages using its quoted title if present, or its ID otherwise.
func named(s *sessionsv1.Session) string {
	if title := plain(s.GetTitle()); title != "" {
		return "“" + title + "”"
	}
	return plain(s.GetId())
}

// plain sanitizes stored text into a single terminal-safe line without ANSI escapes, control codes, bidi controls, or Unicode TAG characters.
func plain(text string) string {
	return strs.Line(term.StripToolMetadata(term.SanitizeDisplay(text)))
}

// lostText formats up to 80 printable single-line characters of a lost message preview after stripping ANSI escapes.
func lostText(text string) string {
	line := strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, term.StripANSI(text)))
	return strs.Fit(line, 80, "...")
}

// resolve looks up a session by exact ID or unique prefix.
func (r *run) resolve(raw string) (*sessionsv1.Session, error) {
	response, err := r.service.Resolve(r.ctx(), &sessionsv1.ResolveRequest{Ref: strings.TrimSpace(raw)})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, notFound(raw)
	}
	if err != nil {
		return nil, err
	}
	return response.GetSession(), nil
}

// confirm prompts for y/yes confirmation, printing declined otherwise. Returns an error mentioning unattended if stdin is non-interactive.
func (r *run) confirm(question, declined, unattended string) (bool, error) {
	c := cli.NewConsole(r.cmd)
	answer, ok := c.Answer(question)
	if !ok {
		r.print("")
		if !c.Interactive() {
			hint := " Run it in a terminal."
			if unattended != "" {
				hint = " Pass " + unattended + " to run it without prompting."
			}
			return false, errors.New("Nothing changed because no interactive terminal is available." + hint)
		}
		r.print(declined)
		return false, nil
	}
	if answer = strings.ToLower(answer); answer == "y" || answer == "yes" {
		return true, nil
	}
	r.print(declined)
	return false, nil
}

// ago formats a timestamp relative to now using the largest unit within a week, Yesterday, or YYYY-MM-DD.
func ago(t time.Time) string {
	switch d := time.Since(t); {
	case t.IsZero():
		return ""
	case d < time.Minute:
		return "Just now"
	case d >= 24*time.Hour && d < 48*time.Hour:
		return "Yesterday"
	case d < 7*24*time.Hour:
		return strs.Capital(strs.Rounded(d)) + " ago"
	}
	return t.Local().Format("2006-01-02")
}

// full resolves a CLI path relative to the user's home or current directory rather than the server's working directory, preserving "", "-", and trailing separators.
func full(path string) string {
	expanded := fsx.ExpandHome(strings.TrimSpace(path))
	if expanded == "" || expanded == "-" || filepath.IsAbs(expanded) {
		return expanded
	}
	absolute, err := filepath.Abs(expanded)
	if err != nil {
		return expanded
	}
	if strings.HasSuffix(expanded, string(filepath.Separator)) {
		absolute += string(filepath.Separator)
	}
	return absolute
}

func updated(s *sessionsv1.Session) time.Time {
	if s.GetUpdated() == nil {
		return time.Time{}
	}
	return s.GetUpdated().AsTime()
}

// Used returns a human-readable relative timestamp for when the session was last active.
func Used(s *sessionsv1.Session) string {
	return ago(updated(s))
}

// source formats a session's display source, noting the original source when it differs from the current surface.
func source(s *sessionsv1.Session) string {
	if s.GetSurface() != "" && s.GetSurface() != s.GetSource() {
		return plain(s.GetSurface()) + ", started in " + plain(s.GetSource())
	}
	return plain(s.GetSource())
}

// workspace returns the short project directory name from the session's git root or working directory.
func workspace(s *sessionsv1.Session) string {
	key := strings.TrimRight(cmp.Or(s.GetGitRoot(), s.GetDirectory()), `/\`)
	if key == "" {
		return ""
	}
	return plain(cmp.Or(filepath.Base(key), key))
}

func addList(parent *cobra.Command, at func(*cobra.Command) *run) {
	var sourceFlag, workspaceFlag string
	var limit int
	list := &cobra.Command{Use: "list", Short: "List your recent sessions",
		Long: "Lists recent sessions with their title, source, project directory, and last active time.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			filter := &sessionsv1.Filter{Limit: int32(limit), Source: sourceFlag, Workspace: workspaceFlag, ByStart: true}
			response, err := r.service.List(r.ctx(), &sessionsv1.ListRequest{Filter: filter})
			if err != nil {
				return err
			}
			rows := response.GetSessions()
			if len(rows) == 0 {
				if sourceFlag != "" || workspaceFlag != "" {
					r.print("No matching sessions. Run icebath sessions list without --source or --workspace to view all sessions.")
				} else {
					r.print("No sessions yet.")
				}
				return nil
			}
			hasWS, hasTitles := workspaceFlag != "", false
			for _, s := range rows {
				hasWS = hasWS || s.GetGitRoot() != "" || s.GetDirectory() != ""
				hasTitles = hasTitles || s.GetTitle() != ""
			}
			title := func(s *sessionsv1.Session) string { return plain(s.GetTitle()) }
			preview := func(s *sessionsv1.Session, n int) string { return strs.Clip(plain(s.GetPreview()), n) }
			var headers []string
			var table [][]string
			switch {
			case hasWS && hasTitles:
				headers = []string{"Title", "Project", "Last used", "ID"}
				for _, s := range rows {
					table = append(table, []string{title(s), workspace(s), Used(s), plain(s.GetId())})
				}
			case hasWS:
				headers = []string{"Preview", "Project", "Last used", "Source", "ID"}
				for _, s := range rows {
					table = append(table, []string{preview(s, 36), workspace(s), Used(s), source(s), plain(s.GetId())})
				}
			case hasTitles:
				headers = []string{"Title", "Preview", "Last used", "ID"}
				for _, s := range rows {
					table = append(table, []string{title(s), preview(s, 38), Used(s), plain(s.GetId())})
				}
			default:
				headers = []string{"Preview", "Last used", "Source", "ID"}
				for _, s := range rows {
					table = append(table, []string{preview(s, 48), Used(s), source(s), plain(s.GetId())})
				}
			}
			cli.NewConsole(cmd).Table(headers, table)
			if response.GetMore() {
				r.printf("\nAdditional sessions are omitted. Pass --limit %s to show more.", strs.Number(float64(2*limit)))
			}
			return nil
		}}
	list.Flags().StringVar(&sourceFlag, "source", "", "Only sessions from this source, such as cli or telegram")
	list.Flags().IntVar(&limit, "limit", 20, "Maximum number of sessions to display")
	list.Flags().StringVar(&workspaceFlag, "workspace", "", "Filter by project name or directory substring")
	parent.AddCommand(list)
}

func addDelete(parent *cobra.Command, at func(*cobra.Command) *run) {
	var yes bool
	command := &cobra.Command{Use: "delete <session_id>", Short: "Delete a session",
		Long: "Deletes a session and its message history after confirmation. Accepts a full ID or unique prefix.",
		Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			session, err := r.resolve(args[0])
			if err != nil {
				return err
			}
			id := session.GetId()
			if !yes {
				kind := "session"
				if session.GetPinned() {
					kind = "pinned session"
				}
				question := fmt.Sprintf("Delete the %s %s and all its messages? Its history cannot be recovered. [y/N] ", kind, named(session))
				ok, err := r.confirm(question, "Nothing was deleted.", "--yes")
				if err != nil || !ok {
					return err
				}
			} else if session.GetPinned() {
				r.printf("⚠ Deleting the pinned session %s.", named(session))
			}
			if _, err := sessions.Resend(r.ctx(), session, sessions.Reread(r.service, id, session.GetProfile()),
				func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.DeleteResponse, error) {
					revision, generation := sessions.Fences(read)
					return r.service.Delete(ctx, &sessionsv1.DeleteRequest{Id: id, Profile: session.GetProfile(), ExpectedRevision: revision,
						ExpectedGeneration: generation})
				}); err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return notFound(args[0])
				}
				return told(r.ctx(), err, clearing(session))
			}
			r.printf("✓ Deleted the session %s.", named(session))
			return nil
		}}
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Delete without asking first")
	parent.AddCommand(command)
}

func addRename(parent *cobra.Command, at func(*cobra.Command) *run) {
	parent.AddCommand(&cobra.Command{Use: "rename <session_id> <title...>", Short: "Set or rename a session title",
		Long: "Sets the title of the specified session.", Example: "  icebath sessions rename 3f2a9c Refactor the parser",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			session, err := r.resolve(args[0])
			if err != nil {
				return err
			}
			title := strings.Join(args[1:], " ")
			switch {
			case strings.TrimSpace(title) == "":
				return errors.New("Title cannot be empty.")
			case strings.ContainsAny(title, "\r\n"):
				return errors.New("Title must fit on a single line.")
			}
			// Renames do not depend on turn state, so pass only the expected revision.
			if _, err := sessions.Resend(r.ctx(), session, sessions.Reread(r.service, session.GetId(), session.GetProfile()),
				func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.RenameResponse, error) {
					revision, _ := sessions.Fences(read)
					return r.service.Rename(ctx, &sessionsv1.RenameRequest{Id: session.GetId(), Title: title, Profile: session.GetProfile(),
						ExpectedRevision: revision})
				}); err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return notFound(args[0])
				}
				return reason(r.ctx(), err)
			}
			r.printf("✓ Renamed session %s to %s.", plain(session.GetId()), plain(title))
			return nil
		}})
}

func addStats(parent *cobra.Command, at func(*cobra.Command) *run) {
	parent.AddCommand(&cobra.Command{Use: "stats", Short: "Show session counts and storage use",
		Long: "Shows session store statistics including session count, message count, and database size.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			stats, err := r.service.Stats(r.ctx(), &sessionsv1.StatsRequest{})
			if err != nil {
				return fmt.Errorf("icebath cannot open your saved sessions. Run icebath sessions repair (which creates a backup first) to fix them.\n%w",
					reason(r.ctx(), err))
			}
			r.printf("Saved sessions for %s\n", plain(stats.GetProfile()))
			pairs := [][2]string{{"Sessions", strs.Number(float64(stats.GetSessions()))}, {"Messages", strs.Number(float64(stats.GetMessages()))}}
			for _, count := range stats.GetSources() {
				if count.GetSessions() > 0 {
					pairs = append(pairs, [2]string{"  From " + plain(count.GetSource()), strs.Count(int(count.GetSessions()), "session")})
				}
			}
			pairs = append(pairs, [2]string{"Database for all profiles", strs.Size(float64(stats.GetBytes()))})
			if stats.GetPath() != "" {
				pairs = append(pairs, [2]string{"File", plain(stats.GetPath())}, [2]string{"Journal mode", plain(stats.GetJournalMode())})
			}
			if indexing := stats.GetIndexing(); indexing != nil {
				pairs = append(pairs, [2]string{"Search index", fmt.Sprintf("Rebuilding (%d%% done, %s of %s messages; searches scan remaining "+
					"messages directly)", indexing.GetPercent(), strs.Number(float64(indexing.GetIndexed())), strs.Number(float64(indexing.GetTotal())))})
			}
			if health := stats.GetHealth(); health != nil {
				pairs = append(pairs, [2]string{"Health", healthWords(health)})
			}
			r.facts(pairs)
			return nil
		}})
}

// healthWords formats the store health probe status for stats output.
func healthWords(health *sessionsv1.Probe) string {
	switch {
	case health.GetState() == string(sessions.StateCorrupt) || health.GetDetail() == sessions.DetailCorrupt:
		return "Damaged. Run icebath sessions repair (creates a backup first) to fix it."
	case health.GetStatus() != string(sessions.ProbeOK):
		if detail := plain(health.GetDetail()); detail != "" {
			return "Cannot be read right now: " + detail
		}
		return "Cannot be read right now"
	case health.GetDetail() == sessions.DetailUninitialized:
		return "No database file yet"
	}
	return "Good"
}

func addPins(parent *cobra.Command, at func(*cobra.Command) *run) {
	pin := func(on bool) func(cmd *cobra.Command, args []string) error {
		return func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			verb := "Pinned"
			if !on {
				verb = "Unpinned"
			}
			var failure error
			for _, raw := range args {
				session, err := r.resolve(raw)
				if err == nil {
					_, err = sessions.Resend(r.ctx(), session, sessions.Reread(r.service, session.GetId(), session.GetProfile()),
						func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.MarkResponse, error) {
							revision, generation := sessions.Fences(read)
							return r.service.Mark(ctx, &sessionsv1.MarkRequest{Id: session.GetId(), Pinned: &on, Profile: session.GetProfile(),
								ExpectedRevision: revision, ExpectedGeneration: generation})
						})
					if connect.CodeOf(err) == connect.CodeNotFound {
						err = notFound(raw)
					}
				}
				// Print resolution or update failures and continue with remaining session IDs.
				if err != nil {
					r.print(reason(r.ctx(), err).Error())
					failure = err
					continue
				}
				line := fmt.Sprintf("✓ %s session %s", verb, plain(session.GetId()))
				if title := plain(session.GetTitle()); title != "" {
					line += ", “" + title + "”"
				}
				r.print(line + ".")
			}
			// Preserve the last failure so callers can detect connection or auth errors.
			if failure != nil {
				return &said{text: fmt.Sprintf("Some sessions could not be %s (see errors above).", strings.ToLower(verb)), cause: failure}
			}
			return nil
		}
	}
	parent.AddCommand(&cobra.Command{Use: "pin <session_ids...>", Short: "Pin sessions so they are never archived",
		Long: "Pins one or more sessions so they are excluded from automatic archiving and remain visible in lists.",
		Args: cobra.MinimumNArgs(1), RunE: pin(true)})
	parent.AddCommand(&cobra.Command{Use: "unpin <session_ids...>", Short: "Unpin sessions",
		Long: "Removes pins from one or more sessions so they can be archived when idle.", Args: cobra.MinimumNArgs(1),
		RunE: pin(false)})
	var asJSON bool
	pinned := &cobra.Command{Use: "pinned", Short: "List your pinned sessions", Long: "Lists all pinned sessions.", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			response, err := r.service.List(r.ctx(), &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{OnlyPinned: true, IncludeArchived: true, IncludeEmpty: true}})
			if err != nil {
				return err
			}
			rows := response.GetSessions()
			if asJSON {
				out := make([]any, 0, len(rows))
				for _, s := range rows {
					var title, active any
					if s.GetTitle() != "" {
						title = s.GetTitle()
					}
					if s.GetUpdated() != nil {
						active = float64(s.GetUpdated().AsTime().UnixNano()) / 1e9
					}
					out = append(out, jsonx.NewObject("id", s.GetId(), "title", title, "source", s.GetSource(), "last_active", active,
						"message_count", s.GetMessages()))
				}
				return r.printJSON(jsonx.Indent(out, true))
			}
			if len(rows) == 0 {
				r.print("You have no pinned sessions. Pin one with icebath sessions pin <session_ids...>.")
				return nil
			}
			var table [][]string
			for _, s := range rows {
				table = append(table, []string{cmp.Or(plain(s.GetTitle()), strs.Clip(plain(s.GetPreview()), 40)), Used(s), plain(s.GetSource()),
					plain(s.GetId())})
			}
			cli.NewConsole(cmd).Table([]string{"Title", "Last used", "Source", "ID"}, table)
			return nil
		}}
	pinned.Flags().BoolVar(&asJSON, "json", false, "Print the list as JSON for backup or restore scripts")
	parent.AddCommand(pinned)
}

func addDiscard(parent *cobra.Command, at func(*cobra.Command) *run) {
	var admissions []string
	var yes bool
	command := &cobra.Command{Use: "discard <session>", Short: "Unblock a session stopped mid-reply",
		Long: "When icebath stops mid-reply, the interrupted message blocks the session until discarded. This CLI command runs the " +
			"equivalent of /discard; discarded messages are not re-sent.",
		Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			lost, err := r.service.Lost(r.ctx(), &sessionsv1.LostRequest{Session: args[0]})
			if err != nil {
				return reason(r.ctx(), err)
			}
			var chosen []string
			texts := map[string]string{}
			for _, admission := range lost.GetAdmissions() {
				if len(admissions) == 0 || slices.Contains(admissions, admission.GetId()) {
					chosen = append(chosen, admission.GetId())
					texts[admission.GetId()] = lostText(admission.GetText())
				}
			}
			var unknown []string
			for _, id := range admissions {
				if !slices.Contains(chosen, id) {
					unknown = append(unknown, plain(id))
				}
			}
			if len(unknown) > 0 {
				slices.Sort(unknown)
				return errors.New("Unknown or already handled admission IDs for this session: " + strings.Join(unknown, ", ") + ".")
			}
			if len(chosen) == 0 {
				r.printf("Session %s has no lost messages to discard.", plain(lost.GetSessionId()))
				return nil
			}
			if !yes {
				if !xterm.IsTerminal(os.Stdin.Fd()) {
					return errors.New("Nothing was discarded because no interactive terminal is available. Pass --yes to discard without prompting.")
				}
				r.printf("Session %s has %s:", plain(lost.GetSessionId()), strs.Count(len(chosen), "lost message"))
				// Show each lost message ID and preview text because lost messages are not automatically re-sent.
				for _, id := range chosen {
					if text := texts[id]; text != "" {
						r.print("  " + plain(id) + ": “" + text + "”")
						continue
					}
					r.print("  " + plain(id))
				}
				ok, err := r.confirm("Discard them? Marked messages will not be re-sent. [y/N] ", "Nothing was discarded.", "--yes")
				if err != nil || !ok {
					return err
				}
			}
			response, err := r.service.Discard(r.ctx(), &sessionsv1.DiscardRequest{Session: lost.GetSessionId(), Admissions: chosen})
			if err != nil {
				return reason(r.ctx(), err)
			}
			for _, id := range response.GetDiscarded() {
				r.print("✓ Discarded " + plain(id) + ".")
			}
			return nil
		}}
	command.Flags().StringArrayVar(&admissions, "admission", nil, "Lost admission ID to discard instead of all (repeatable)")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Proceed without confirmation (required in non-interactive shells)")
	parent.AddCommand(command)
}

// prompts converts prompt findings into JSON objects for --json output.
func prompts(findings []*sessionsv1.PromptFinding) []any {
	out := make([]any, 0, len(findings))
	for _, f := range findings {
		out = append(out, jsonx.NewObject("id", f.GetId(), "prompt_chars", f.GetPromptChars(), "reason", f.GetReason()))
	}
	return out
}

func addRepairPrompts(parent *cobra.Command, at func(*cobra.Command) *run) {
	var apply, asJSON bool
	command := &cobra.Command{Use: "repair-prompts [session_id]", Short: "Find and clear damaged system prompts",
		Long: "Finds saved system prompts missing required tool guidance so sessions do not continue with broken prompts. Clearing a " +
			"prompt forces the next reply to rebuild and save a valid one. Prompts with unreadable tool metadata are reported untouched. " +
			"Nothing changes unless --apply is passed; passing a session ID clears its prompt unconditionally.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			target := ""
			if len(args) == 1 {
				target = args[0]
			}
			report, err := r.service.RepairPrompts(r.ctx(), &sessionsv1.RepairPromptsRequest{SessionId: target})
			if err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return notFound(target)
				}
				return err
			}
			// payload prints the repair report as JSON, including cleared and held sessions (empty arrays for dry runs).
			payload := func(applied *sessionsv1.RepairPromptsResponse) error {
				return r.printJSON(jsonx.Indent(jsonx.NewObject("findings", prompts(report.GetFindings()), "unverifiable",
					prompts(report.GetUnverifiable()), "apply", apply, "cleared", applied.GetCleared(), "held", prompts(applied.GetHeld())), true))
			}
			if len(report.GetFindings()) == 0 {
				switch {
				case asJSON:
					return payload(nil)
				case report.GetEmpty():
					r.printf("Session %s has no saved system prompt.", plain(report.GetSessionId()))
				default:
					r.print("✓ No saved system prompt is damaged.")
					if n := len(report.GetUnverifiable()); n > 0 {
						r.printf("%s could not be verified due to missing tool metadata and remained unchanged.",
							strs.Count(n, "saved prompt"))
					}
				}
				return nil
			}
			if !asJSON {
				for _, f := range report.GetFindings() {
					r.printf("  %s, %s: %s", plain(f.GetId()), strs.Counted(float64(f.GetPromptChars()), "characters"), strs.Sentence(plain(f.GetReason())))
				}
				if n := len(report.GetUnverifiable()); n > 0 {
					r.printf("\nSkipped %s missing tool metadata needed for verification.", strs.Count(n, "saved prompt"))
				}
			}
			if !apply {
				if asJSON {
					return payload(nil)
				}
				r.printf("\n%s can be repaired. Re-run with --apply to clear them; the next reply rebuilds each prompt (causing one prompt "+
					"cache miss).", strs.Count(len(report.GetFindings()), "saved prompt"))
				return nil
			}
			if !asJSON {
				ok, err := r.confirm(fmt.Sprintf("Clear %s? Each session will rebuild its prompt on the next reply. [y/N] ",
					strs.Count(len(report.GetFindings()), "saved prompt")), "Nothing changed.", "--json")
				if err != nil || !ok {
					return err
				}
			}
			applied, err := r.service.RepairPrompts(r.ctx(), &sessionsv1.RepairPromptsRequest{SessionId: report.GetSessionId(), Apply: true})
			if err != nil {
				return err
			}
			if asJSON {
				return payload(applied)
			}
			if n := len(applied.GetCleared()); n > 0 {
				r.printf("\n✓ Cleared %s. Each session will rebuild and save a new prompt on its next reply.", strs.Count(n, "saved prompt"))
			} else {
				r.print("\nNo saved prompts were cleared.")
			}
			held := applied.GetHeld()
			if len(held) == 0 {
				return nil
			}
			r.printf("\nSkipped %s currently running in another window, process, or the server:", strs.Count(len(held), "saved prompt"))
			for _, f := range held {
				r.printf("  %s: %s", plain(f.GetId()), strs.Sentence(plain(f.GetReason())))
			}
			r.print("These sessions keep their current prompts. Run icebath sessions refresh-prompts to rebuild prompts across the whole " +
				"profile on each session's next message, or run repair-prompts --apply again once they stop.")
			return nil
		}}
	command.Flags().BoolVar(&apply, "apply", false, "Clear damaged prompts instead of only reporting them")
	command.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON, and with --apply clear without asking")
	parent.AddCommand(command)
}

func addRefreshPrompts(parent *cobra.Command, at func(*cobra.Command) *run) {
	var session string
	var asJSON bool
	command := &cobra.Command{Use: "refresh-prompts", Short: "Rebuild session system prompts",
		Long: "Marks all sessions (or the session passed to --session) to rebuild their saved system prompts on the next message after " +
			"changes to SOUL.md, skills, or context files. History and session IDs are preserved, and each refreshed session incurs one " +
			"prompt cache miss. Works while a server is running and across restarts.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			response, err := r.service.RefreshPrompts(r.ctx(), &sessionsv1.RefreshPromptsRequest{SessionId: session})
			if err != nil {
				return reason(r.ctx(), err)
			}
			if asJSON {
				var id any
				if response.GetSessionId() != "" {
					id = response.GetSessionId()
				}
				return r.printJSON(jsonx.Dumps(jsonx.NewObject("epoch", response.GetEpoch(), "session_id", id, "sessions", response.GetSessions()), jsonx.Style{}))
			}
			scope := "all sessions"
			if id := response.GetSessionId(); id != "" {
				scope = "session " + plain(id)
			}
			r.printf("✓ Marked %s to rebuild system prompts (%s had a saved prompt).", scope, strs.Count(int(response.GetSessions()), "session"))
			r.print("Each session will rebuild its prompt from SOUL.md, context files, and settings on its next message, causing one prompt cache " +
				"miss while preserving history.")
			return nil
		}}
	command.Flags().StringVar(&session, "session", "", "Target session ID or unique ID prefix")
	command.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	parent.AddCommand(command)
}
