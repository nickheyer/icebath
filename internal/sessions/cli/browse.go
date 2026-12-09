package cli

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shows the sessions browse loads so the user can pick a session to open, and can offer to delete each session through remove. Pick
// gives the id picked, or an empty id when the user picks nothing. It gives false when it can't draw in the console's terminal, and
// browse then lists the sessions by number. The numbered list is the default picker, and a frontend gives its own through Picking
type Picker interface {
	Pick(console *cli.Console, sessions []*sessionsv1.Session, remove func(session *sessionsv1.Session) error) (string, bool)
}

var statusTags = map[string]string{"complete": "Done", "interrupted": "Stopped", "error": "Failed", "empty": "Empty"}

// How the last reply in a session went, in a word: Done, Stopped, Failed or Empty
func Status(s *sessionsv1.Session) string {
	return statusTags[s.GetStatus()]
}

// Label returns the name for a session in a list: its title, otherwise the start of its first message, otherwise the start of its id.
// Each comes from Title, Preview and ID, so it is safe to print in a terminal.
func Label(s *sessionsv1.Session) string {
	return cmp.Or(Title(s), Preview(s), strs.Head(ID(s), 18))
}

// Title returns the session title as one line that is safe to print in a terminal, empty when the session has no title
func Title(s *sessionsv1.Session) string {
	return plain(s.GetTitle())
}

// Preview returns the start of the first message in the session as one line that is safe to print in a terminal
func Preview(s *sessionsv1.Session) string {
	return plain(s.GetPreview())
}

// From returns where the session came from, such as cli or telegram, as one line that is safe to print in a terminal
func From(s *sessionsv1.Session) string {
	return plain(s.GetSource())
}

// ID returns the session id as one line that is safe to print in a terminal. A session imported from another agent keeps the id that
// agent gave it.
func ID(s *sessionsv1.Session) string {
	return plain(s.GetId())
}

func addBrowse(parent *cobra.Command, at func(*cobra.Command) *run) {
	var sourceFlag string
	var limit int
	command := &cobra.Command{Use: "browse", Short: "Pick a session from a list and resume it",
		Long: "Opens a list of your sessions in this terminal, where you search them, pick one and resume it in the app. Without a " +
			"terminal, browse asks for a number instead.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			if limit == 0 {
				limit = 500
			}
			filter := &sessionsv1.Filter{Limit: int32(limit), Source: sourceFlag, Status: true, ByStart: true}
			response, err := r.service.List(r.ctx(), &sessionsv1.ListRequest{Filter: filter})
			if err != nil {
				return err
			}
			listed := response.GetSessions()
			if len(listed) == 0 {
				r.print("No sessions yet.")
				return nil
			}
			// The picker records each session it deletes here. When the picker gives up, the numbered list skips those sessions. A failed
			// delete comes back in the words sessions.Told gives it, which the picker shows as the service error's own
			var mu sync.Mutex
			deleted := map[string]bool{}
			remove := func(session *sessionsv1.Session) error {
				_, err := sessions.Resend(r.ctx(), session, sessions.Reread(r.service, session.GetId(), session.GetProfile()),
					func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.DeleteResponse, error) {
						revision, generation := sessions.Fences(read)
						return r.service.Delete(ctx, &sessionsv1.DeleteRequest{Id: session.GetId(), Profile: session.GetProfile(),
							ExpectedRevision: revision, ExpectedGeneration: generation})
					})
				if err != nil {
					return sessions.Tell(lang.Of(r.ctx()), err, clearing(session))
				}
				mu.Lock()
				deleted[session.GetId()] = true
				mu.Unlock()
				return nil
			}
			console := cli.NewConsole(cmd)
			chosen, shown := r.picker.Pick(console, slices.Clone(listed), remove)
			if !shown {
				mu.Lock()
				left := slices.DeleteFunc(slices.Clone(listed), func(s *sessionsv1.Session) bool { return deleted[s.GetId()] })
				mu.Unlock()
				if len(left) > 0 {
					chosen, _ = numbered{}.Pick(console, left, remove)
				}
			}
			if chosen == "" {
				r.print("No session was opened.")
				return nil
			}
			r.print("Opening the session " + plain(chosen) + "...")
			return openApp(r.ctx(), r.conn, r.app, chosen)
		}}
	command.Flags().StringVar(&sourceFlag, "source", "", "Only sessions from this source, such as cli or telegram")
	command.Flags().IntVar(&limit, "limit", 500, "Largest number of sessions to load")
	parent.AddCommand(command)
}

// Picker for a plain terminal: the sessions as numbered rows in a table, then a prompt for the number to open. q, an empty line or the
// end of the input picks nothing
type numbered struct{}

func (numbered) Pick(console *cli.Console, sessions []*sessionsv1.Session, _ func(session *sessionsv1.Session) error) (string, bool) {
	console.Say("\n  Your sessions. Type a session number to open it, or q to cancel.\n")
	table := make([][]string, len(sessions))
	for i, s := range sessions {
		table[i] = []string{strs.Number(float64(i + 1)), strs.Clip(Label(s), 50), Status(s), strs.Number(float64(s.GetMessages())), Used(s),
			From(s)}
	}
	console.Table([]string{"Number", "Title", "Status", "Messages", "Last used", "Source"}, table)
	last := strs.Number(float64(len(sessions)))
	for {
		line, ok := console.Answer("\n  Session to open, from 1 to " + last + ": ")
		if !ok || slices.Contains([]string{"", "q", "quit", "exit"}, strings.ToLower(line)) {
			return "", true
		}
		n, err := strconv.Atoi(line)
		switch {
		case err != nil:
			console.Say("  Type a number, or q to cancel.")
		case n < 1 || n > len(sessions):
			console.Say("  Pick a number from 1 to " + last + ", or q to cancel.")
		default:
			return sessions[n-1].GetId(), true
		}
	}
}
