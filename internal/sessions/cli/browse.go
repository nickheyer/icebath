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

// Picker displays loaded sessions so the user can select a session to open or delete it via remove.
// Pick returns the selected session ID, or "" if cancelled. It returns false when it cannot draw in the console terminal, falling back to a numbered list.
// A frontend can register a custom Picker via Picking.
type Picker interface {
	Pick(console *cli.Console, sessions []*sessionsv1.Session, remove func(session *sessionsv1.Session) error) (string, bool)
}

var statusTags = sync.OnceValue(func() map[string]string {
	return map[string]string{"complete": "Done", "interrupted": "Stopped", "error": "Failed", "empty": "Empty"}
})

// Status returns a short status label for the session's last reply: Done, Stopped, Failed, or Empty.
func Status(s *sessionsv1.Session) string {
	return statusTags()[s.GetStatus()]
}

// Label returns the session's display label: Title, then Preview, then the prefix of ID. All values are sanitized for terminal output.
func Label(s *sessionsv1.Session) string {
	return cmp.Or(Title(s), Preview(s), strs.Head(ID(s), 18))
}

// Title returns the sanitized single-line session title, or "" if unset.
func Title(s *sessionsv1.Session) string {
	return plain(s.GetTitle())
}

// Preview returns the sanitized single-line start of the session's first message.
func Preview(s *sessionsv1.Session) string {
	return plain(s.GetPreview())
}

// From returns the sanitized single-line session source, such as cli or telegram.
func From(s *sessionsv1.Session) string {
	return plain(s.GetSource())
}

// ID returns the sanitized single-line session ID. Imported sessions retain their original ID.
func ID(s *sessionsv1.Session) string {
	return plain(s.GetId())
}

func addBrowse(parent *cobra.Command, at func(*cobra.Command) *run) {
	var sourceFlag string
	var limit int
	command := &cobra.Command{Use: "browse", Short: "Pick a session from a list and resume it",
		Long:        "Opens an interactive list of your sessions to search, pick, and resume in the app. Without a terminal, browse prompts for a session number instead.",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{opensApp: "true"},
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
			// Track deleted sessions so the numbered fallback skips them. Failed deletes return the formatted error from sessions.Tell.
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
			if idx := slices.IndexFunc(listed, func(s *sessionsv1.Session) bool { return s.GetId() == chosen }); idx >= 0 &&
				listed[idx].GetSource() == sessions.SourceKanban {
				return sessions.KanbanRefusal(chosen)
			}
			if resolved, err := r.service.Resolve(r.ctx(), &sessionsv1.ResolveRequest{Ref: chosen, Tip: true}); err == nil &&
				resolved.GetSession().GetSource() == sessions.SourceKanban {
				return sessions.KanbanRefusal(resolved.GetSession().GetId())
			}
			r.print("Opening session " + plain(chosen) + "...")
			return openApp(r.ctx(), r.conn, r.app, chosen)
		}}
	command.Flags().StringVar(&sourceFlag, "source", "", "Only sessions from this source, such as cli or telegram")
	command.Flags().IntVar(&limit, "limit", 500, "Largest number of sessions to load")
	parent.AddCommand(command)
}

// numbered implements Picker using a plain numbered table and prompt. Entering q, an empty line, or EOF cancels.
type numbered struct{}

func (numbered) Pick(console *cli.Console, sessions []*sessionsv1.Session, _ func(session *sessionsv1.Session) error) (string, bool) {
	console.Say("\n  Your sessions. Enter a session number to open it, or q to cancel.\n")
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
