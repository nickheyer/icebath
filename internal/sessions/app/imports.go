package app

import (
	"cmp"
	"errors"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// importJobs returns a job for each agent importer on the server, with the place where that agent keeps its sessions, then a job for a
// session file from any of those agents, then the job that restores an icebath backup
func (s *storage) importJobs() []*job {
	var jobs []*job
	var titles []string
	for _, importer := range s.importers {
		titles = append(titles, importer.GetTitle())
		jobs = append(jobs, &job{title: importer.GetTitle(), about: "Copy a conversation " + importer.GetTitle() + " keeps " + sessions.Kept(importer) +
			" into icebath", verb: "choose", run: func(*cards.List) tea.Cmd { return s.discover(importer) }})
	}
	if len(titles) > 0 {
		jobs = append(jobs, &job{title: "File", about: "Copy a conversation from a " + strs.Or(titles) + " session file",
			verb: "choose", run: func(*cards.List) tea.Cmd { return s.fromFile() }})
	}
	return append(jobs, &job{title: "Backup", about: "Restore sessions from an icebath JSONL export into this profile", verb: "choose",
		run: func(*cards.List) tea.Cmd { return s.fromBackup() }})
}

// discover lists the conversations that the agent kept, newest first, and imports the conversation that the user picks
func (s *storage) discover(importer *sessionsv1.Importer) tea.Cmd {
	title := importer.GetTitle()
	s.hub.Busy("Looking for " + title + " sessions...")
	return tui.Call(s.hub, func() (*sessionsv1.ImportableResponse, error) {
		return s.service.Importable(s.kit.Env.Ctx, &sessionsv1.ImportableRequest{Importer: importer.GetName(), Profile: s.profile})
	}, func(found *sessionsv1.ImportableResponse) tea.Cmd {
		s.hub.Quiet()
		conversations := found.GetSessions()
		if len(conversations) == 0 {
			return s.hub.Fail("There are no " + title + " sessions in " + fsx.Tilde(found.GetFolder()) + ".")
		}
		return s.kit.PickFrom(s.hub, title, []string{"icebath only reads these files and never changes them."}, "Import",
			importChoices(conversations), "", func(choice tui.Choice) tea.Cmd { return s.adopt(choice.ID, importer.GetName()) })
	})
}

// importChoices returns a choice for each conversation another agent kept: its title, or its file name without the extension, then when
// it changed, the folder it worked in and its message count. The title, the file name and the folder come from a file another agent
// wrote, so each shows as one line that is safe to draw, as the sessions import command prints them. The choice keeps the path as it is.
func importChoices(conversations []*sessionsv1.Importable) []tui.Choice {
	choices := make([]tui.Choice, len(conversations))
	for i, f := range conversations {
		where := ""
		if folder := plain(filepath.Base(f.GetDirectory())); f.GetDirectory() != "" && folder != "" {
			where = ", in " + folder
		}
		name := cmp.Or(plain(f.GetTitle()), plain(strings.TrimSuffix(filepath.Base(f.GetPath()), filepath.Ext(f.GetPath()))))
		choices[i] = tui.Choice{ID: f.GetPath(), Title: name,
			Detail: f.GetModified().AsTime().Local().Format("Jan 2 15:04") + where + ", " + strs.Count(int(f.GetMessages()), "message")}
	}
	return choices
}

// fromFile asks for the path to another agent's session file and imports it. When the path does not identify the agent, adopt asks which
// agent made the file
func (s *storage) fromFile() tea.Cmd {
	field := cards.Field{ID: "path", Label: "File", Required: true, Path: cards.PathFile, Help: "A session file from another agent."}
	return s.kit.Ask(s.hub, "Import a file", field, "Import", func(text string) tea.Cmd {
		return s.adopt(s.path(text), "")
	})
}

// adopt stores the file conversation as a new profile session, unless the profile imported it before, then opens that session. When the
// file path does not identify exactly one agent, adopt first asks which agent made the file
func (s *storage) adopt(path, importer string) tea.Cmd {
	s.hub.Busy("Importing...")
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
		return tea.Batch(s.hub.Leave(), s.kit.WM.Toast(note, wm.Success, wm.DefaultToastTTL),
			s.kit.OpenSession(adopted.GetProfile(), adopted.GetSessionId()), s.load())
	})
}

// fromBackup asks for an icebath JSONL export, then restores on a job page each session from the export that the store lacks, into the
// page profile
func (s *storage) fromBackup() tea.Cmd {
	field := cards.Field{ID: "path", Label: "File", Required: true, Path: cards.PathFile, Help: "An icebath JSONL export."}
	return s.kit.Ask(s.hub, "Restore a backup", field, "Restore", func(text string) tea.Cmd {
		request := &sessionsv1.RestoreRequest{Path: s.path(text), Profile: s.profile}
		return s.kit.Job(s.hub, "Restoring", func(out tui.Output) tui.Outcome { return s.restore(request, out) }, s.load)
	})
}

// restore restores the sessions in the export that the store lacks and writes each line and status of the restore to out. A line and a
// status can quote a session title or id from the export file, so each is made safe to draw first.
func (s *storage) restore(request *sessionsv1.RestoreRequest, out tui.Output) tui.Outcome {
	stream, err := s.service.Restore(s.kit.Env.Ctx, request)
	if err != nil {
		return tui.Outcome{Err: err}
	}
	defer stream.Close()
	return Through(stream.Receive, func(response *sessionsv1.RestoreResponse, outcome *tui.Outcome) {
		line, status := drawable(response.GetLine()), plain(response.GetStatus())
		switch {
		case response.GetFailed():
			outcome.Err = errors.New(line)
		case line != "":
			out.Line(line, lineTone(response.GetTone()))
		case status != "":
			out.Status(status)
		}
	})
}
