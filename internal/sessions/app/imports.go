package app

import (
	"cmp"
	"errors"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Most conversations of another agent an import lists
const importListed = 50

// A row for each agent the server imports from with where it keeps its sessions, one for a file of any of them, then the one that brings
// back a backup of icebath
func (s *storage) importJobs() []*job {
	var jobs []*job
	var titles []string
	for _, importer := range s.importers {
		titles = append(titles, importer.GetTitle())
		jobs = append(jobs, &job{title: importer.GetTitle(), about: "Copy a conversation " + importer.GetTitle() + " keeps " + sessions.Kept(importer) +
			" into icebath", verb: "choose", run: func(*cards.List) tea.Cmd { return s.discover(importer) }})
	}
	if len(titles) > 0 {
		jobs = append(jobs, &job{title: "File", about: "Copy the conversation in a session file of " + strs.Or(titles) + " you name",
			verb: "choose", run: func(*cards.List) tea.Cmd { return s.fromFile() }})
	}
	return append(jobs, &job{title: "Backup", about: "Bring back the sessions of a JSONL export of icebath into this profile", verb: "choose",
		run: func(*cards.List) tea.Cmd { return s.fromBackup() }})
}

// Lists the conversations the agent kept, newest first, and imports the one picked
func (s *storage) discover(importer *sessionsv1.Importer) tea.Cmd {
	title := importer.GetTitle()
	s.hub.Busy("Looking for " + title + " sessions…")
	return tui.Call(s.hub, func() (*sessionsv1.ImportableResponse, error) {
		return s.service.Importable(s.kit.Env.Ctx, &sessionsv1.ImportableRequest{Importer: importer.GetName(), Limit: importListed,
			Profile: s.profile})
	}, func(found *sessionsv1.ImportableResponse) tea.Cmd {
		s.hub.Quiet()
		conversations := found.GetSessions()
		if len(conversations) == 0 {
			return s.hub.Fail("There are no " + title + " sessions in " + fsx.Tilde(found.GetFolder()) + ".")
		}
		choices := make([]tui.Choice, len(conversations))
		for i, f := range conversations {
			where := ""
			if f.GetDirectory() != "" {
				where = ", in " + filepath.Base(f.GetDirectory())
			}
			name := cmp.Or(f.GetTitle(), strings.TrimSuffix(filepath.Base(f.GetPath()), filepath.Ext(f.GetPath())))
			choices[i] = tui.Choice{ID: f.GetPath(), Title: strs.Clip(name, 60),
				Detail: f.GetModified().AsTime().Local().Format("Jan 2 15:04") + where + ", " + strs.Count(int(f.GetMessages()), "message")}
		}
		return s.kit.PickFrom(s.hub, title, []string{"icebath only reads these files and never changes them."}, "Import", choices, "",
			func(choice tui.Choice) tea.Cmd { return s.adopt(choice.ID, importer.GetName()) })
	})
}

// Asks for the path of a session file of another agent and imports it, asking which agent made it when its path does not say
func (s *storage) fromFile() tea.Cmd {
	field := cards.Field{ID: "path", Label: "File", Required: true, Path: cards.PathFile,
		Help: "A session file of another agent, such as ~/.claude/projects/app/1234.jsonl."}
	return s.kit.Ask(s.hub, "Import a file", field, "Import", func(text string) tea.Cmd {
		return s.adopt(s.path(text), "")
	})
}

// Stores the conversation of the file as a new session of the profile, unless the profile imported it before, then opens it; a file whose
// path names no agent, or several, asks which made it first
func (s *storage) adopt(path, importer string) tea.Cmd {
	s.hub.Busy("Importing…")
	return tui.Call(s.hub, func() (*sessionsv1.AdoptResponse, error) {
		return s.service.Adopt(s.kit.Env.Ctx, &sessionsv1.AdoptRequest{Path: path, Importer: importer, Profile: s.profile})
	}, func(adopted *sessionsv1.AdoptResponse) tea.Cmd {
		s.hub.Quiet()
		if choices := adopted.GetChoices(); len(choices) > 0 {
			picks := make([]tui.Choice, len(choices))
			for i, choice := range choices {
				picks[i] = tui.Choice{ID: choice.GetName(), Title: choice.GetTitle(), Detail: strs.Capital("keeps its sessions " + sessions.Kept(choice))}
			}
			return s.kit.Pick(s.hub, "Which agent made it?", "Import", picks, "", func(choice tui.Choice) tea.Cmd { return s.adopt(path, choice.ID) })
		}
		note := "Imported the " + adopted.GetTitle() + " session."
		if adopted.GetBefore() {
			note = "This " + adopted.GetTitle() + " session was imported before."
		}
		open, _ := s.kit.Slash("/resume " + profile.Join(adopted.GetProfile(), adopted.GetSessionId()))
		return tea.Batch(s.hub.Leave(), s.kit.WM.Toast(note, wm.Success, wm.DefaultToastTTL), open, s.load())
	})
}

// Asks for a JSONL export of icebath, then brings back on a job page the sessions of it the store does not hold yet, into the profile of
// the page
func (s *storage) fromBackup() tea.Cmd {
	example := fsx.Tilde(filepath.Join(cmp.Or(s.stats.GetExports(), "exports"), "icebath_sessions.jsonl"))
	field := cards.Field{ID: "path", Label: "File", Required: true, Path: cards.PathFile, Help: "A JSONL export, such as " + example + "."}
	return s.kit.Ask(s.hub, "Restore a backup", field, "Restore", func(text string) tea.Cmd {
		request := &sessionsv1.RestoreRequest{Path: s.path(text), Profile: s.profile}
		return s.kit.Job(s.hub, "Restoring", func(out tui.Output) tui.Outcome {
			stream, err := s.service.Restore(s.kit.Env.Ctx, request)
			if err != nil {
				return tui.Outcome{Err: err}
			}
			defer stream.Close()
			return Through(stream.Receive, func(response *sessionsv1.RestoreResponse, outcome *tui.Outcome) {
				switch {
				case response.GetFailed():
					outcome.Err = errors.New(response.GetLine())
				case response.GetLine() != "":
					out.Line(response.GetLine(), lineTone(response.GetTone()))
				case response.GetStatus() != "":
					out.Status(response.GetStatus())
				}
			})
		}, s.load)
	})
}
