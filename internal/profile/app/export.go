package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Asks where to save a profile and exports it there, the job finishing once it is saved
func (p *profiles) export(row *profilev1.Profile) tea.Cmd {
	if row == nil {
		return nil
	}
	name := row.GetName()
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Export " + name,
		Fields: []cards.Field{{ID: "file", Label: "File", Path: cards.PathFile,
			Help: "Where to save it, such as ~/" + name + ".tar.gz. Tab completes it.\nLeave it empty to save it in the folder icebath keeps exports in."}},
		Submit: "Export",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			output := strings.TrimSpace(values["file"])
			p.hub.Busy("Exporting " + name + "…")
			return tui.Call(p.hub, func() ([2]string, error) {
				exported, path, err := write(p.kit, p.service, name, output)
				return [2]string{exported, path}, err
			}, func(done [2]string) tea.Cmd {
				return tea.Batch(p.hub.Done("Exported "+done[0]+" to "+fsx.Tilde(done[1])+"."), p.hub.Finish(form))
			})
		},
	})
	return p.hub.Push(form)
}

// Writes a profile's archive where asked, else in the folder exports go to: its name and where it went
func write(kit *tui.Kit, service profilev1connect.ProfileServiceClient, name, output string) (string, string, error) {
	exported, err := service.Export(kit.Env.Ctx, &profilev1.ExportRequest{Name: name})
	if err != nil {
		return "", "", err
	}
	path, err := profile.SaveArchive(exported.GetArchive(), exported.GetFileName(), output)
	return exported.GetName(), path, err
}

// /export: alone, the job of exporting the profile in use on the page of Profiles; with a profile and a file, the export itself on that page.
// The words are read as a line of a chat is, so a file whose name holds a space is given in quotes and a path of Windows keeps its
// backslashes
func exportSlash(kit *tui.Kit, argument string) tea.Cmd {
	if strings.TrimSpace(argument) == "" {
		return kit.Open(Screen, atExport)
	}
	if words, err := strs.Chat(argument); err != nil || len(words) > 2 {
		return kit.WM.Toast("/export takes a profile and the file to write, such as /export work ~/work.tar.gz.", wm.Warn, wm.DefaultToastTTL)
	}
	return kit.Open(Screen, atExportTo+argument)
}

// Exports the profile the words name to the file after it, else to the folder icebath keeps exports in, saying where it went
func (p *profiles) exportTo(argument string) tea.Cmd {
	words, err := strs.Chat(argument)
	if err != nil || len(words) == 0 || len(words) > 2 {
		return p.hub.Fail("/export takes a profile and the file to write, such as /export work ~/work.tar.gz.")
	}
	name, output := words[0].Text, ""
	if len(words) == 2 {
		output = words[1].Text
	}
	p.hub.Busy("Exporting " + name + "…")
	return tui.Call(p.hub, func() ([2]string, error) {
		exported, path, err := write(p.kit, p.service, name, output)
		return [2]string{exported, path}, err
	}, func(done [2]string) tea.Cmd {
		return p.hub.Done("Exported " + done[0] + " to " + fsx.Tilde(done[1]) + ".")
	})
}
