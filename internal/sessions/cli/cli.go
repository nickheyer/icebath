package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	picked "github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Runs the terminal app, opening the session in the context in place of a new chat
type App func(ctx context.Context, conn *connect.Client) error

type commands struct {
	app App
}

func Register(host *cli.CLI, app App) {
	host.Register(commands{app: app})
}

// What every subcommand works with: the session service and where it writes
type run struct {
	cmd     *cobra.Command
	service sessionsv1connect.SessionServiceClient
	conn    *connect.Client
	app     App
}

func (r *run) ctx() context.Context { return r.cmd.Context() }

func (r *run) print(text string) {
	fmt.Fprintln(r.cmd.OutOrStdout(), text)
}

// Prints a line of a task with the mark of its tone after its indent: a tick for what went well, a warning sign, a cross for what went wrong
func (r *run) say(line string, tone sessionsv1.Tone) {
	mark := map[sessionsv1.Tone]string{sessionsv1.Tone_TONE_GOOD: "✓ ", sessionsv1.Tone_TONE_WARN: "⚠ ", sessionsv1.Tone_TONE_BAD: "✗ "}[tone]
	body := strings.TrimLeft(line, " ")
	r.print(line[:len(line)-len(body)] + mark + body)
}

func (r *run) printf(format string, args ...any) {
	fmt.Fprintf(r.cmd.OutOrStdout(), format+"\n", args...)
}

func (c commands) Commands(conn *connect.Client) []*cobra.Command {
	service := sessionsv1connect.NewSessionServiceClient(conn)
	at := func(cmd *cobra.Command) *run { return &run{cmd: cmd, service: service, conn: conn, app: c.app} }
	group := &cobra.Command{
		Use:     "sessions",
		GroupID: cli.GroupSessions,
		Short:   "List, rename, export and clean up your sessions",
		Long: "A session is one conversation with the agent, kept with its history. Use these commands to find, rename, export, archive and " +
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
	search := &cobra.Command{Use: "search <words...>", Short: "Search the messages of your sessions",
		Long: "Searches what you and the agent wrote in every stored session and prints each match: its session, when it was written, who " +
			"wrote it and the words around it. With -p, only the sessions of that profile are searched. Go on in a session a match is in " +
			"with icebath chat -r and its id.",
		Example: "  icebath sessions search login bug\n  icebath sessions search --limit 5 \"rate limit\"",
		Args:    cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			order := "newest"
			if oldest {
				order = "oldest"
			}
			response, err := r.service.Search(r.ctx(), &sessionsv1.SearchRequest{Query: strings.Join(args, " "), Limit: int32(limit), Sort: order,
				ExcludeSources: []string{"tool"}, Profile: picked.Picked(r.ctx())})
			if err != nil {
				return err
			}
			hits := response.GetHits()
			if len(hits) == 0 {
				r.print("No message of your sessions holds those words.")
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
					who = strs.Filled("The tool "+hit.GetToolName(), "A tool")
				}
				r.print(c.Paint(hit.GetSessionId(), cli.Bold) + c.Paint("  "+shown(hit.GetTime())+" · "+strs.Filled(who, "A message"), cli.Dim))
				// The match is marked by the store between >>> and <<<
				snippet := strs.Line(hit.GetSnippet())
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

// Text when an id names no session
func notFound(raw string) error {
	return fmt.Errorf("There is no session %s. Run icebath sessions list to find its id.", raw)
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

// Session as a sentence names it: its title in quotes, else its id
func named(s *sessionsv1.Session) string {
	if s.GetTitle() != "" {
		return "“" + s.GetTitle() + "”"
	}
	return s.GetId()
}

// Session an id or the unique start of one names
func (r *run) resolve(raw string) (*sessionsv1.Session, error) {
	response, err := r.service.Resolve(r.ctx(), &sessionsv1.ResolveRequest{Profile: picked.Picked(r.ctx()), Ref: strings.TrimSpace(raw)})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, notFound(raw)
	}
	if err != nil {
		return nil, err
	}
	return response.GetSession(), nil
}

// Whether the person answers yes: declined says the text and goes on with nothing done, a closed stdin with no terminal tells how to
// run it unattended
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

// How long ago a time was, as listings show it: in its largest whole unit within a week, a day ago as yesterday, else its day
func ago(t time.Time) string {
	switch d := time.Since(t); {
	case t.IsZero():
		return "Unknown"
	case d < time.Minute:
		return "Just now"
	case d >= 24*time.Hour && d < 48*time.Hour:
		return "Yesterday"
	case d < 7*24*time.Hour:
		return strs.Capital(strs.Rounded(d)) + " ago"
	}
	return t.Local().Format("2006-01-02")
}

// Full path of a path as the person typed it in this shell: ~ for the home folder, one that is not full inside this shell's folder whatever
// folder the server works in, and a folder typed with its separator after it keeping it; - and empty as they are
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

func padLeft(text string, width int) string {
	if n := utf8.RuneCountInString(text); n < width {
		return strings.Repeat(" ", width-n) + text
	}
	return text
}

func updated(s *sessionsv1.Session) time.Time {
	if s.GetUpdated() == nil {
		return time.Time{}
	}
	return s.GetUpdated().AsTime()
}

// Source as listings show it: where it was made when that differs from where it lives
func source(s *sessionsv1.Session) string {
	if s.GetCreatedSource() != "" && s.GetCreatedSource() != s.GetSource() {
		return s.GetSource() + ", started in " + s.GetCreatedSource()
	}
	return cmp.Or(s.GetSource(), "Unknown")
}

func workspace(s *sessionsv1.Session) string {
	key := strings.TrimRight(cmp.Or(s.GetGitRoot(), s.GetDirectory()), `/\`)
	if key == "" {
		return "None"
	}
	return cmp.Or(filepath.Base(key), key)
}

func addList(parent *cobra.Command, at func(*cobra.Command) *run) {
	var sourceFlag, workspaceFlag string
	var limit int
	list := &cobra.Command{Use: "list", Short: "List your recent sessions",
		Long: "Lists the most recent sessions with their title, where they came from, their folder and when they were last used.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			filter := &sessionsv1.Filter{Limit: int32(limit), Source: sourceFlag, Workspace: workspaceFlag, ByStart: true, Profile: picked.Picked(r.ctx())}
			if sourceFlag == "" {
				filter.ExcludeSources = []string{"tool"}
			}
			response, err := r.service.List(r.ctx(), &sessionsv1.ListRequest{Filter: filter})
			if err != nil {
				return err
			}
			rows := response.GetSessions()
			if len(rows) == 0 {
				if sourceFlag != "" || workspaceFlag != "" {
					r.print("No session matches. Run icebath sessions list without --source and --workspace to see every session.")
				} else {
					r.print("You have no sessions yet. Run icebath to start one.")
				}
				return nil
			}
			hasWS, hasTitles := workspaceFlag != "", false
			for _, s := range rows {
				hasWS = hasWS || s.GetGitRoot() != "" || s.GetDirectory() != ""
				hasTitles = hasTitles || s.GetTitle() != ""
			}
			title := func(s *sessionsv1.Session) string { return cmp.Or(s.GetTitle(), "Untitled") }
			preview := func(s *sessionsv1.Session, n int) string {
				return strs.Clip(cmp.Or(s.GetPreview(), "No messages yet"), n)
			}
			var headers []string
			var table [][]string
			switch {
			case hasWS && hasTitles:
				headers = []string{"Title", "Project", "Last used", "ID"}
				for _, s := range rows {
					table = append(table, []string{title(s), workspace(s), ago(updated(s)), s.GetId()})
				}
			case hasWS:
				headers = []string{"Preview", "Project", "Last used", "Source", "ID"}
				for _, s := range rows {
					table = append(table, []string{preview(s, 36), workspace(s), ago(updated(s)), source(s), s.GetId()})
				}
			case hasTitles:
				headers = []string{"Title", "Preview", "Last used", "ID"}
				for _, s := range rows {
					table = append(table, []string{title(s), preview(s, 38), ago(updated(s)), s.GetId()})
				}
			default:
				headers = []string{"Preview", "Last used", "Source", "ID"}
				for _, s := range rows {
					table = append(table, []string{preview(s, 48), ago(updated(s)), source(s), s.GetId()})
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
	list.Flags().StringVar(&workspaceFlag, "workspace", "", "Only sessions of one project, matched by part of its path or its name")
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
			if _, err := r.service.Delete(r.ctx(), &sessionsv1.DeleteRequest{Id: id, Profile: session.GetProfile()}); err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return notFound(args[0])
				}
				return errors.New(strs.Sentence(tui.Reason(err)))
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
			if _, err := r.service.Rename(r.ctx(), &sessionsv1.RenameRequest{Id: session.GetId(), Title: title, Profile: session.GetProfile()}); err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return notFound(args[0])
				}
				return errors.New(strs.Sentence(tui.Reason(err)))
			}
			r.printf("✓ The session %s is now called %s.", session.GetId(), title)
			return nil
		}})
}

func addStats(parent *cobra.Command, at func(*cobra.Command) *run) {
	parent.AddCommand(&cobra.Command{Use: "stats", Short: "Show how many sessions are kept and their size",
		Long: "Shows statistics of the session store, such as how many sessions and messages it holds and how much space it takes.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			stats, err := r.service.Stats(r.ctx(), &sessionsv1.StatsRequest{Profile: picked.Picked(r.ctx())})
			if err != nil {
				return fmt.Errorf("icebath can't open your saved sessions. Run icebath sessions repair to fix them, which makes a backup first.\n%s",
					strs.Sentence(tui.Reason(err)))
			}
			r.printf("The saved sessions of %s\n", stats.GetProfile())
			pairs := [][2]string{{"Sessions", strs.Number(float64(stats.GetSessions()))}, {"Messages", strs.Number(float64(stats.GetMessages()))}}
			for _, count := range stats.GetSources() {
				if count.GetSessions() > 0 {
					pairs = append(pairs, [2]string{"  From " + count.GetSource(), strs.Count(int(count.GetSessions()), "session")})
				}
			}
			pairs = append(pairs, [2]string{"Database of every profile", strs.Size(float64(stats.GetBytes()))})
			if stats.GetPath() != "" {
				pairs = append(pairs, [2]string{"File", stats.GetPath()}, [2]string{"Journal mode", stats.GetJournalMode()})
			}
			if indexing := stats.GetIndexing(); indexing != nil {
				pairs = append(pairs, [2]string{"Search index", fmt.Sprintf("Rebuilding, %d%% done, %s of %s messages. Searches read the rest "+
					"directly meanwhile.", indexing.GetPercent(), strs.Number(float64(indexing.GetIndexed())), strs.Number(float64(indexing.GetTotal())))})
			}
			r.facts(pairs)
			return nil
		}})
}

func addPins(parent *cobra.Command, at func(*cobra.Command) *run) {
	pin := func(on bool) func(cmd *cobra.Command, args []string) error {
		return func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			failed := false
			for _, raw := range args {
				session, err := r.resolve(raw)
				if err == nil {
					_, err = r.service.Mark(r.ctx(), &sessionsv1.MarkRequest{Id: session.GetId(), Pinned: &on, Profile: session.GetProfile()})
				}
				if err != nil {
					r.print(notFound(raw).Error())
					failed = true
					continue
				}
				verb := "Pinned"
				if !on {
					verb = "Unpinned"
				}
				line := fmt.Sprintf("✓ %s the session %s", verb, session.GetId())
				if session.GetTitle() != "" {
					line += ", “" + session.GetTitle() + "”"
				}
				r.print(line + ".")
			}
			if failed {
				return errors.New("Some of those sessions were not found, as said above.")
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
			response, err := r.service.List(r.ctx(), &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{OnlyPinned: true, IncludeArchived: true, IncludeEmpty: true,
				Profile: picked.Picked(r.ctx())}})
			if err != nil {
				return err
			}
			rows := response.GetSessions()
			if asJSON {
				type entry struct {
					ID           string   `json:"id"`
					Title        *string  `json:"title"`
					Source       string   `json:"source"`
					LastActive   *float64 `json:"last_active"`
					MessageCount int64    `json:"message_count"`
				}
				out := []entry{}
				for _, s := range rows {
					e := entry{ID: s.GetId(), Source: s.GetSource(), MessageCount: s.GetMessages()}
					if s.GetTitle() != "" {
						title := s.GetTitle()
						e.Title = &title
					}
					if s.GetUpdated() != nil {
						seconds := float64(s.GetUpdated().AsTime().UnixNano()) / 1e9
						e.LastActive = &seconds
					}
					out = append(out, e)
				}
				data, err := json.MarshalIndent(out, "", "  ")
				if err != nil {
					return err
				}
				r.print(string(data))
				return nil
			}
			if len(rows) == 0 {
				r.print("You have no pinned sessions. Pin one with icebath sessions pin <session_ids...>.")
				return nil
			}
			var table [][]string
			for _, s := range rows {
				table = append(table, []string{cmp.Or(s.GetTitle(), strs.Clip(s.GetPreview(), 40), "Untitled"), ago(updated(s)), cmp.Or(s.GetSource(), "Unknown"),
					s.GetId()})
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
			"that from the command line, as /discard does in a chat. The lost message is not sent again.",
		Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			lost, err := r.service.Lost(r.ctx(), &sessionsv1.LostRequest{Session: args[0], Profile: picked.Picked(r.ctx())})
			if err != nil {
				return errors.New(strs.Sentence(tui.Reason(err)))
			}
			var chosen []string
			for _, admission := range lost.GetAdmissions() {
				if len(admissions) == 0 || slices.Contains(admissions, admission.GetId()) {
					chosen = append(chosen, admission.GetId())
				}
			}
			var unknown []string
			for _, id := range admissions {
				if !slices.Contains(chosen, id) {
					unknown = append(unknown, id)
				}
			}
			if len(unknown) > 0 {
				slices.Sort(unknown)
				return errors.New("These are not lost messages of this session: " + strings.Join(unknown, ", ") + ".")
			}
			if len(chosen) == 0 {
				r.printf("The session %s has no lost message, so there is nothing to discard.", lost.GetSessionId())
				return nil
			}
			if !yes {
				if !term.IsTerminal(os.Stdin.Fd()) {
					return errors.New("Nothing was discarded, because there is no terminal to ask in. Pass --yes to discard without asking.")
				}
				r.printf("The session %s has %s that icebath lost:", lost.GetSessionId(), strs.Count(len(chosen), "lost message"))
				for _, id := range chosen {
					r.print("  " + id)
				}
				ok, err := r.confirm("Discard them? They are marked as handled and never sent again. [y/N] ", "Nothing was discarded.", "--yes")
				if err != nil || !ok {
					return err
				}
			}
			response, err := r.service.Discard(r.ctx(), &sessionsv1.DiscardRequest{Session: lost.GetSessionId(), Admissions: chosen,
				Profile: picked.Picked(r.ctx())})
			if err != nil {
				return errors.New(strs.Sentence(tui.Reason(err)))
			}
			for _, id := range response.GetDiscarded() {
				r.print("✓ Discarded " + id + ".")
			}
			return nil
		}}
	command.Flags().StringArrayVar(&admissions, "admission", nil, "Lost message to discard by id, instead of all of them, repeatable")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Go ahead without asking, which you need when no terminal can ask")
	parent.AddCommand(command)
}

func addRepairPrompts(parent *cobra.Command, at func(*cobra.Command) *run) {
	var apply, asJSON bool
	command := &cobra.Command{Use: "repair-prompts [session_id]", Short: "Find and clear damaged system prompts",
		Long: "Finds saved system prompts that lack the guidance their tools need, so a session would go on with a damaged prompt. Clearing " +
			"a prompt makes the next reply build and save a healthy one. Prompts whose tools cannot be read are reported and never changed by " +
			"a scan. Nothing changes unless you pass --apply. Naming a session clears its prompt even when the prompt is healthy.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			r := at(cmd)
			target := ""
			if len(args) == 1 {
				target = args[0]
			}
			report, err := r.service.RepairPrompts(r.ctx(), &sessionsv1.RepairPromptsRequest{SessionId: target, Profile: picked.Picked(r.ctx())})
			if err != nil {
				if connect.CodeOf(err) == connect.CodeNotFound {
					return notFound(target)
				}
				return err
			}
			payload := func(cleared []string) string {
				if cleared == nil {
					cleared = []string{}
				}
				data, _ := json.MarshalIndent(map[string]any{"findings": report.GetFindings(), "unverifiable": report.GetUnverifiable(), "apply": apply,
					"cleared": cleared}, "", "  ")
				return string(data)
			}
			if len(report.GetFindings()) == 0 {
				switch {
				case asJSON:
					r.print(payload(nil))
				case report.GetEmpty():
					r.printf("%s has no saved system prompt, so there is nothing to clear.", report.GetSessionId())
				default:
					r.print("✓ No saved system prompt is damaged.")
					if n := len(report.GetUnverifiable()); n > 0 {
						r.printf("%s could not be checked, because they keep too little about their tools, and were left as they are.",
							strs.Count(n, "saved prompt"))
					}
				}
				return nil
			}
			if !asJSON {
				for _, f := range report.GetFindings() {
					r.printf("  %s, %s: %s", f.GetId(), strs.Counted(float64(f.GetPromptChars()), "characters"), strs.Sentence(f.GetReason()))
				}
				if n := len(report.GetUnverifiable()); n > 0 {
					r.printf("\nSkipped %s that keep too little about their tools to check.", strs.Count(n, "saved prompt"))
				}
			}
			if !apply {
				if asJSON {
					r.print(payload(nil))
				} else {
					r.printf("\n%s can be repaired. Run the command again with --apply to clear them. The next reply in each session builds a "+
						"healthy prompt, which misses the prompt cache once.", strs.Count(len(report.GetFindings()), "saved prompt"))
				}
				return nil
			}
			if !asJSON {
				ok, err := r.confirm(fmt.Sprintf("Clear %s? Each session builds a new one at its next reply. [y/N] ",
					strs.Count(len(report.GetFindings()), "saved prompt")), "Nothing changed.", "--json")
				if err != nil || !ok {
					return err
				}
			}
			applied, err := r.service.RepairPrompts(r.ctx(), &sessionsv1.RepairPromptsRequest{SessionId: report.GetSessionId(), Apply: true,
				Profile: picked.Picked(r.ctx())})
			if err != nil {
				return err
			}
			if asJSON {
				r.print(payload(applied.GetCleared()))
				return nil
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
	command := &cobra.Command{Use: "refresh-prompts", Short: "Have sessions rebuild their system prompt",
		Long: "After you change SOUL.md, skills or context files, refresh-prompts asks every session, or the one --session names, to rebuild " +
			"its saved system prompt once, at its next message. History and session ids stay. Each refreshed session costs one miss of the " +
			"prompt cache. refresh-prompts works while a server runs and across restarts.",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			response, err := r.service.RefreshPrompts(r.ctx(), &sessionsv1.RefreshPromptsRequest{SessionId: session, Profile: picked.Picked(r.ctx())})
			if err != nil {
				return errors.New(strs.Sentence(tui.Reason(err)))
			}
			if asJSON {
				var id any
				if response.GetSessionId() != "" {
					id = response.GetSessionId()
				}
				data, err := json.Marshal(struct {
					SessionID any   `json:"session_id"`
					Sessions  int64 `json:"sessions"`
				}{id, response.GetSessions()})
				if err != nil {
					return err
				}
				r.print(string(data))
				return nil
			}
			scope := "every session"
			if id := response.GetSessionId(); id != "" {
				scope = "the session " + id
			}
			r.printf("✓ Asked %s to build its system prompt again. %s a saved prompt.", scope, strs.Count(int(response.GetSessions()), "session")+" had")
			r.print("Each builds its prompt from SOUL.md, the context files and the settings at its next message, which misses the prompt cache once. " +
				"The history of each session stays.")
			return nil
		}}
	command.Flags().StringVar(&session, "session", "", "Session to refresh, by id or the unique start of one")
	command.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	parent.AddCommand(command)
}
