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

// importJobs builds import job entries for each registered agent importer, generic file import, and JSONL backup restore.
func (s *storage) importJobs() []*job {
	var jobs []*job
	var titles []string
	for _, importer := range s.importers {
		titles = append(titles, importer.GetTitle())
		jobs = append(jobs, &job{title: importer.GetTitle(), about: "Import conversations stored by " + importer.GetTitle() + " " + sessions.Kept(importer),
			verb: "choose", run: func(*cards.List) tea.Cmd { return s.discover(importer) }})
	}
	if len(titles) > 0 {
		jobs = append(jobs, &job{title: "File", about: "Import a conversation from a " + strs.Or(titles) + " session file",
			verb: "choose", run: func(*cards.List) tea.Cmd { return s.fromFile() }})
	}
	return append(jobs, &job{title: "Backup", about: "Restore sessions from an icebath JSONL export into this profile", verb: "choose",
		run: func(*cards.List) tea.Cmd { return s.fromBackup() }})
}

// discover lists importable sessions from importer and imports the user's selection.
func (s *storage) discover(importer *sessionsv1.Importer) tea.Cmd {
	title := importer.GetTitle()
	s.hub.Busy("Searching for " + title + " sessions...")
	return tui.Call(s.hub, func() (*sessionsv1.ImportableResponse, error) {
		return s.service.Importable(s.kit.Env.Ctx, &sessionsv1.ImportableRequest{Importer: importer.GetName(), Profile: s.profile})
	}, func(found *sessionsv1.ImportableResponse) tea.Cmd {
		s.hub.Quiet()
		conversations := found.GetSessions()
		if len(conversations) == 0 {
			return s.hub.Fail("No " + title + " sessions found in " + fsx.Tilde(found.GetFolder()) + ".")
		}
		return s.kit.PickFrom(s.hub, title, []string{"icebath only reads these files and never modifies them."}, "Import",
			importChoices(conversations), "", func(choice tui.Choice) tea.Cmd {
				return s.adopt(&sessionsv1.AdoptRequest{Handle: choice.ID, Importer: importer.GetName(), Profile: s.profile})
			})
	})
}

// importChoices formats discovered sessions into sanitized picker choices keyed by their opaque handles.
func importChoices(conversations []*sessionsv1.Importable) []tui.Choice {
	choices := make([]tui.Choice, len(conversations))
	for i, f := range conversations {
		where := ""
		if folder := plain(filepath.Base(f.GetDirectory())); f.GetDirectory() != "" && folder != "" {
			where = ", in " + folder
		}
		name := cmp.Or(plain(f.GetTitle()), plain(strings.TrimSuffix(filepath.Base(f.GetPath()), filepath.Ext(f.GetPath()))))
		choices[i] = tui.Choice{ID: f.GetHandle(), Title: name,
			Detail: f.GetModified().AsTime().Local().Format("Jan 2 15:04") + where + ", " + strs.Count(int(f.GetMessages()), "message")}
	}
	return choices
}

// fromFile prompts for a session file path and imports it.
func (s *storage) fromFile() tea.Cmd {
	field := cards.Field{ID: "path", Label: "File", Required: true, Path: cards.PathFile, Help: "Path to a session file from another agent."}
	return s.kit.Ask(s.hub, "Import a file", field, "Import", func(text string) tea.Cmd {
		return s.adopt(&sessionsv1.AdoptRequest{Path: s.path(text), Profile: s.profile})
	})
}

// adopt imports the file request names (prompting for the importer if the file is ambiguous) and opens the resulting session.
func (s *storage) adopt(request *sessionsv1.AdoptRequest) tea.Cmd {
	s.hub.Busy("Importing...")
	return tui.Call(s.hub, func() (*sessionsv1.AdoptResponse, error) {
		return s.service.Adopt(s.kit.Env.Ctx, request)
	}, func(adopted *sessionsv1.AdoptResponse) tea.Cmd {
		s.hub.Quiet()
		if choices := adopted.GetChoices(); len(choices) > 0 {
			picks := make([]tui.Choice, len(choices))
			for i, choice := range choices {
				picks[i] = tui.Choice{ID: choice.GetName(), Title: choice.GetTitle(), Detail: strs.Capital("stores sessions " + sessions.Kept(choice))}
			}
			return s.kit.Pick(s.hub, "Which agent created this file?", "Import", picks, "", func(choice tui.Choice) tea.Cmd {
				return s.adopt(&sessionsv1.AdoptRequest{Path: request.GetPath(), Handle: request.GetHandle(), Importer: choice.ID, Profile: s.profile})
			})
		}
		note := "Imported session " + adopted.GetTitle() + "."
		if adopted.GetBefore() {
			note = "Session " + adopted.GetTitle() + " was already imported."
		}
		return tea.Batch(s.hub.Leave(), s.kit.WM.Toast(note, wm.Success, wm.DefaultToastTTL),
			s.kit.OpenSession(adopted.GetProfile(), adopted.GetSessionId()), s.load())
	})
}

// fromBackup prompts for an icebath JSONL export path and restores missing sessions into the current profile.
func (s *storage) fromBackup() tea.Cmd {
	field := cards.Field{ID: "path", Label: "File", Required: true, Path: cards.PathFile, Help: "Path to an icebath JSONL export."}
	return s.kit.Ask(s.hub, "Restore a backup", field, "Restore", func(text string) tea.Cmd {
		request := &sessionsv1.RestoreRequest{Path: s.path(text), Profile: s.profile}
		return s.kit.Job(s.hub, "Restoring", func(out tui.Output) tui.Outcome { return s.restore(request, out) }, s.load)
	})
}

// restore streams backup restore progress to out, sanitizing control characters from untrusted file lines and statuses.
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
