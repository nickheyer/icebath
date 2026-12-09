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

// Runs the terminal app, opening the session in the context in place of a new session
type App func(ctx context.Context, conn *connect.Client) error

// The sessions command and its subcommands. A picked session opens in the app, and browse shows the sessions in the picker
type Commands struct {
	app    App
	picker Picker
}

// Builds the sessions commands on the app given. Until a frontend gives a picker, browse lists the sessions by number
func New(app App) *Commands {
	return &Commands{app: app, picker: numbered{}}
}

// Makes browse show the sessions in a picker from a frontend. When that picker can't draw in the terminal, browse lists the sessions by
// number
func (c *Commands) Picking(picker Picker) {
	c.picker = picker
}

func Register(host *cli.CLI, commands *Commands) {
	host.Register(commands)
}

// State of one subcommand run: its command, the session service and its connection, the app and the picker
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

// Prints a line from a task, with a mark for its tone after the indent: a tick when it went well, a warning sign, or a cross when it went
// wrong
func (r *run) say(line string, tone sessionsv1.Tone) {
	mark := map[sessionsv1.Tone]string{sessionsv1.Tone_TONE_GOOD: "✓ ", sessionsv1.Tone_TONE_WARN: "⚠ ", sessionsv1.Tone_TONE_BAD: "✗ "}[tone]
	body := strings.TrimLeft(line, " ")
	r.print(line[:len(line)-len(body)] + mark + body)
}

func (r *run) printf(format string, args ...any) {
	fmt.Fprintf(r.cmd.OutOrStdout(), format+"\n", args...)
}

// printJSON prints the JSON that jsonx wrote, or returns the error it gave. The --json outputs use jsonx because it writes JSON the way
// upstream's json.dumps does: every character past ASCII and DEL come out as \u escapes, so a C1 control or a bidi control in a stored
// title reaches the script that reads the JSON and never acts on the terminal.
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
		Short:   "List, rename, export and clean up your sessions",
		Long: "A session is your work with the agent, kept with its history. Use these commands to find, rename, export, archive and " +
			"delete sessions, and to keep the session store healthy.",
		Args: cobra.NoArgs,
	}
	for _, add := range []func(*cobra.Command, func(*cobra.Command) *run){
		addList, addSearch, addExport, addDelete, addPrune, addArchive, addOptimize, addCleanMarkers, addOptimizeStorage, addRepair, addJournalMode,
		addRepairPrompts, addRefreshPrompts, addRecover, addStats, addRename, addDiscard, addPins, addBrowse, addImport,
	} {
		add(group, at)
	}
	return []*cobra.Command{group}
}

// Searches what was written in the stored sessions for words: each match with its session, when it was written, who wrote it and the
// words around it, the newest first
func addSearch(parent *cobra.Command, at func(*cobra.Command) *run) {
	var limit int
	var oldest bool
	search := &cobra.Command{Use: "search <words...>", Short: "Search session messages",
		Long: "Searches what you and the agent wrote in every stored session and prints each match: its session, when it was written, who " +
			"wrote it and the words around it. With -p, only that profile's sessions are searched. Continue a matching session " +
			"from the Sessions screen in the terminal app, or with icebath -r and its id.",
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
				r.print("No message in your sessions matches those words.")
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
					who = "A tool"
					if tool := plain(hit.GetToolName()); tool != "" {
						who = "The tool " + tool
					}
				}
				r.print(c.Paint(plain(hit.GetSessionId()), cli.Bold) + c.Paint("  "+shown(hit.GetTime())+" · "+strs.Filled(who, "A message"), cli.Dim))
				// The store marks the match between >>> and <<<. NUL and SOH replace the marks only after plain drops every NUL and SOH
				// in the stored text, so stored text can never fake a mark.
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
	search.Flags().IntVar(&limit, "limit", 20, "The most matches to print")
	search.Flags().BoolVar(&oldest, "oldest", false, "Print the oldest matches first")
	parent.AddCommand(search)
}

// Error when no session has the id typed, or an id that starts with the text typed. A script can pass an id it read from stored or
// foreign text, so the id prints through plain.
func notFound(raw string) error {
	return fmt.Errorf("There is no session %s. Run icebath sessions list to find its id.", plain(raw))
}

// Prints labels and their values, each value after its label padded to the widest
func (r *run) facts(pairs [][2]string) {
	width := 0
	for _, pair := range pairs {
		width = max(width, cli.Width(pair[0])+1)
	}
	for _, pair := range pairs {
		r.print(cli.Pad(pair[0]+":", width) + "  " + pair[1])
	}
}

// named returns the words a sentence uses for a session: the title in quotes, otherwise the session id
func named(s *sessionsv1.Session) string {
	if title := plain(s.GetTitle()); title != "" {
		return "“" + title + "”"
	}
	return plain(s.GetId())
}

// plain returns stored text as one line that is safe to print in a terminal. term.SanitizeDisplay removes the escape sequences and
// control characters that could clear the screen, retitle the window or hide a line, and every run of spaces and line breaks
// becomes one space. term.StripToolMetadata then removes the bidi controls that would turn the columns after the text around and the
// Unicode TAG characters a terminal never shows.
func plain(text string) string {
	return strs.Line(term.StripToolMetadata(term.SanitizeDisplay(text)))
}

// lostText returns the start of a lost message for the discard list, at most 80 characters on one line. term.StripANSI removes the
// escape sequences, every character a terminal does not print becomes a space, and every run of spaces becomes one space.
func lostText(text string) string {
	line := strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, term.StripANSI(text)))
	return strs.Fit(line, 80, "...")
}

// Finds the session by its id, or by the start of an id no other session shares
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

// Whether the user answers yes. Any other answer prints the declined text, and nothing changes. Without a terminal for the answer,
// the error says how to run the command unattended
func (r *run) confirm(question, declined, unattended string) (bool, error) {
	c := cli.NewConsole(r.cmd)
	answer, ok := c.Answer(question)
	if !ok {
		r.print("")
		if !c.Interactive() {
			hint := " Run it in a terminal."
			if unattended != "" {
				hint = " Pass " + unattended + " to run it without asking."
			}
			return false, errors.New("Nothing changed, because there is no terminal to answer in." + hint)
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

// How long ago a time was, as listings show it: in its largest whole unit within a week, a day ago as yesterday, otherwise its day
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

// Full path for a path typed in this shell. A leading ~ means the home folder, and a relative path starts from this shell's folder
// rather than from the server's working folder. A trailing separator stays on, and - or an empty path comes back unchanged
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

// When a session was last used, such as Just now, Yesterday, 3 hours ago or a date
func Used(s *sessionsv1.Session) string {
	return ago(updated(s))
}

// source returns the session source the way listings show it: where the session is now, and where it started when the two differ
func source(s *sessionsv1.Session) string {
	if s.GetSurface() != "" && s.GetSurface() != s.GetSource() {
		return plain(s.GetSurface()) + ", started in " + plain(s.GetSource())
	}
	return plain(s.GetSource())
}

// workspace returns the project folder name for a session, which is the last part of its git root or folder path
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
		Long: "Lists the most recent sessions with their title, where they came from, their folder and when they were last used.",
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
					r.print("No session matches. Run icebath sessions list without --source and --workspace to see every session.")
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
				r.printf("\nMore sessions are not shown. Add --limit %s to see more.", strs.Number(float64(2*limit)))
			}
			return nil
		}}
	list.Flags().StringVar(&sourceFlag, "source", "", "Only sessions from this source, such as cli or telegram")
	list.Flags().IntVar(&limit, "limit", 20, "Largest number of sessions to show")
	list.Flags().StringVar(&workspaceFlag, "workspace", "", "Only sessions for one project, matched by its name or by any part in its path")
	parent.AddCommand(list)
}

func addDelete(parent *cobra.Command, at func(*cobra.Command) *run) {
	var yes bool
	command := &cobra.Command{Use: "delete <session_id>", Short: "Delete a session",
		Long: "Deletes the session and its history, after asking. The id may be the start of one, as long as no other id starts the same.",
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
				question := fmt.Sprintf("Delete the %s %s and all its messages? Its history can't be brought back. [y/N] ", kind, named(session))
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
	parent.AddCommand(&cobra.Command{Use: "rename <session_id> <title...>", Short: "Set or change the title of a session",
		Long: "Gives the session the title you write after its id.", Example: "  icebath sessions rename 3f2a9c Refactor the parser",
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
				return errors.New("Give the session a title.")
			case strings.ContainsAny(title, "\r\n"):
				return errors.New("A title must fit on one line.")
			}
			// A title is no turn's work, so the rename carries the revision it read and no generation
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
			r.printf("✓ The session %s is now called %s.", plain(session.GetId()), plain(title))
			return nil
		}})
}

func addStats(parent *cobra.Command, at func(*cobra.Command) *run) {
	parent.AddCommand(&cobra.Command{Use: "stats", Short: "Show session counts and storage use",
		Long: "Shows session store statistics, such as its session count, message count and size.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			stats, err := r.service.Stats(r.ctx(), &sessionsv1.StatsRequest{})
			if err != nil {
				return fmt.Errorf("icebath can't open your saved sessions. Run icebath sessions repair to fix them, which makes a backup first.\n%w",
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
				pairs = append(pairs, [2]string{"Search index", fmt.Sprintf("Rebuilding, %d%% done, %s of %s messages. Searches read the rest "+
					"directly meanwhile.", indexing.GetPercent(), strs.Number(float64(indexing.GetIndexed())), strs.Number(float64(indexing.GetTotal())))})
			}
			if health := stats.GetHealth(); health != nil {
				pairs = append(pairs, [2]string{"Health", healthWords(health)})
			}
			r.facts(pairs)
			return nil
		}})
}

// healthWords returns the stats line for the health that the service reports: damaged, unreadable with the kind of error, no database
// file yet, or good
func healthWords(health *sessionsv1.Probe) string {
	switch {
	case health.GetState() == string(sessions.StateCorrupt) || health.GetDetail() == sessions.DetailCorrupt:
		return "Damaged. Run icebath sessions repair to fix it, which makes a backup first."
	case health.GetStatus() != string(sessions.ProbeOK):
		if detail := plain(health.GetDetail()); detail != "" {
			return "Can't be read right now, " + detail
		}
		return "Can't be read right now"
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
				// A session that is not there prints the not found line, and any other failure prints the reason the service gives
				if err != nil {
					r.print(reason(r.ctx(), err).Error())
					failure = err
					continue
				}
				line := fmt.Sprintf("✓ %s the session %s", verb, plain(session.GetId()))
				if title := plain(session.GetTitle()); title != "" {
					line += ", “" + title + "”"
				}
				r.print(line + ".")
			}
			// The last failure stays under the closing words, so a server that went away or a refused password is still said as such
			if failure != nil {
				return &said{text: fmt.Sprintf("Some of those sessions were not %s, as said above.", strings.ToLower(verb)), cause: failure}
			}
			return nil
		}
	}
	parent.AddCommand(&cobra.Command{Use: "pin <session_ids...>", Short: "Pin sessions so they are never archived",
		Long: "Pins one or more sessions. A pinned session is never archived for being idle and always shows in lists.",
		Args: cobra.MinimumNArgs(1), RunE: pin(true)})
	parent.AddCommand(&cobra.Command{Use: "unpin <session_ids...>", Short: "Unpin sessions",
		Long: "Takes the pin off one or more sessions, so they can be archived for being idle again.", Args: cobra.MinimumNArgs(1),
		RunE: pin(false)})
	var asJSON bool
	pinned := &cobra.Command{Use: "pinned", Short: "List your pinned sessions", Long: "Lists every pinned session.", Args: cobra.NoArgs,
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
	pinned.Flags().BoolVar(&asJSON, "json", false, "Print the list as JSON, for scripts that back up or restore pins")
	parent.AddCommand(pinned)
}

func addDiscard(parent *cobra.Command, at func(*cobra.Command) *run) {
	var admissions []string
	var yes bool
	command := &cobra.Command{Use: "discard <session>", Short: "Unblock a session that icebath stopped mid-reply",
		Long: "When icebath stops in the middle of a reply, the message that was lost blocks the session until you discard it. discard does " +
			"that from the command line, as /discard does in a session. The lost message is not sent again.",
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
				return errors.New("These are not lost messages from this session: " + strings.Join(unknown, ", ") + ".")
			}
			if len(chosen) == 0 {
				r.printf("The session %s has no lost message, so there is nothing to discard.", plain(lost.GetSessionId()))
				return nil
			}
			if !yes {
				if !xterm.IsTerminal(os.Stdin.Fd()) {
					return errors.New("Nothing was discarded, because there is no terminal to ask in. Pass --yes to discard without asking.")
				}
				r.printf("The session %s has %s that icebath lost:", plain(lost.GetSessionId()), strs.Count(len(chosen), "lost message"))
				// Each lost message shows its id and the start of its text, because icebath never sends a lost message again automatically
				for _, id := range chosen {
					if text := texts[id]; text != "" {
						r.print("  " + plain(id) + ": “" + text + "”")
						continue
					}
					r.print("  " + plain(id))
				}
				ok, err := r.confirm("Discard them? They are marked as handled and never sent again. [y/N] ", "Nothing was discarded.", "--yes")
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
	command.Flags().StringArrayVar(&admissions, "admission", nil, "Lost message to discard by id, instead of all of them, repeatable")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Go ahead without asking, which you need when no terminal can ask")
	parent.AddCommand(command)
}

// prompts returns the prompt findings for the --json report, each an object with the keys id, prompt_chars and reason, and an empty list
// when there is no finding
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
		Long: "Finds saved system prompts that lack the guidance their tools need, so a session would continue with a damaged prompt. Clearing " +
			"a prompt makes the next reply build and save a healthy one. Prompts whose tools cannot be read are reported and never changed by " +
			"a scan. Nothing changes unless you pass --apply. Naming a session clears its prompt even when the prompt is healthy.",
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
			// payload prints the report as JSON, its keys in the order upstream writes them and an empty list for nothing cleared
			payload := func(cleared []string) error {
				return r.printJSON(jsonx.Indent(jsonx.NewObject("findings", prompts(report.GetFindings()), "unverifiable",
					prompts(report.GetUnverifiable()), "apply", apply, "cleared", cleared), true))
			}
			if len(report.GetFindings()) == 0 {
				switch {
				case asJSON:
					return payload(nil)
				case report.GetEmpty():
					r.printf("%s has no saved system prompt, so there is nothing to clear.", plain(report.GetSessionId()))
				default:
					r.print("✓ No saved system prompt is damaged.")
					if n := len(report.GetUnverifiable()); n > 0 {
						r.printf("%s could not be checked because they have too little tool information, and were not changed.",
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
					r.printf("\nSkipped %s that keep too little about their tools to check.", strs.Count(n, "saved prompt"))
				}
			}
			if !apply {
				if asJSON {
					return payload(nil)
				}
				r.printf("\n%s can be repaired. Run the command again with --apply to clear them. The next reply in each session builds a "+
					"healthy prompt, which misses the prompt cache once.", strs.Count(len(report.GetFindings()), "saved prompt"))
				return nil
			}
			if !asJSON {
				ok, err := r.confirm(fmt.Sprintf("Clear %s? Each session builds a new one at its next reply. [y/N] ",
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
				return payload(applied.GetCleared())
			}
			r.printf("\n✓ Cleared %s. The next reply in each session builds and saves a healthy prompt.", strs.Count(len(applied.GetCleared()), "saved prompt"))
			return nil
		}}
	command.Flags().BoolVar(&apply, "apply", false, "Clear the damaged prompts instead of only reporting them")
	command.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON, and with --apply clear without asking")
	parent.AddCommand(command)
}

func addRefreshPrompts(parent *cobra.Command, at func(*cobra.Command) *run) {
	var session string
	var asJSON bool
	command := &cobra.Command{Use: "refresh-prompts", Short: "Rebuild session system prompts",
		Long: "After you change SOUL.md, skills or context files, refresh-prompts asks every session, or the one --session names, to rebuild " +
			"its saved system prompt once, at its next message. History and session ids stay. Each refreshed session costs one prompt " +
			"cache miss. refresh-prompts works while a server runs and across restarts.",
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
			scope := "every session"
			if id := response.GetSessionId(); id != "" {
				scope = "the session " + plain(id)
			}
			r.printf("✓ Asked %s to build its system prompt again. %s a saved prompt.", scope, strs.Count(int(response.GetSessions()), "session")+" had")
			r.print("Each builds its prompt from SOUL.md, the context files and the settings at its next message, which misses the prompt cache once. " +
				"Each session keeps its history.")
			return nil
		}}
	command.Flags().StringVar(&session, "session", "", "Session to refresh, by id or the unique start of one")
	command.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	parent.AddCommand(command)
}
