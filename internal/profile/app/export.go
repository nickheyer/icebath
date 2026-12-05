package app

import (
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// export asks where to save a profile and exports it there. The job finishes when the profile is saved.
func (p *profiles) export(row *profilev1.Profile) tea.Cmd {
	if row == nil {
		return nil
	}
	name := row.GetName()
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Export " + name,
		Fields: []cards.Field{{ID: "file", Label: "File", Path: cards.PathFile}},
		Submit: "Export",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			output := strings.TrimSpace(values["file"])
			p.hub.Busy("Exporting " + name + "...")
			return tui.Call(p.hub, func() ([2]string, error) {
				exported, path, err := write(p.kit, p.service, name, output)
				return [2]string{exported, path}, err
			}, func(done [2]string) tea.Cmd {
				return tea.Batch(p.hub.Done("Exported "+done[0]+" to "+filepath.Clean(done[1])+"."), p.hub.Finish(form))
			})
		},
	})
	return p.hub.Push(form)
}

// Writes a profile's archive where asked, otherwise in the folder exports go to: its name and where it went
func write(kit *tui.Kit, service profilev1connect.ProfileServiceClient, name, output string) (string, string, error) {
	exported, err := service.Export(kit.Env.Ctx, &profilev1.ExportRequest{Name: name})
	if err != nil {
		return "", "", err
	}
	path, err := profile.SaveArchive(exported.GetArchive(), exported.GetFileName(), output)
	return exported.GetName(), path, err
}

// exportSlash answers /export: without arguments, it opens the job of exporting the current profile on the Profiles page, and with a
// profile and a file, it runs the export on that page. The arguments are read like a line typed in a session, so a file name with a space
// is given in quotes and a Windows path keeps its backslashes.
func exportSlash(kit *tui.Kit, argument string) tea.Cmd {
	if strings.TrimSpace(argument) == "" {
		return kit.Open(Screen, atExport)
	}
	if words, err := strs.Chat(argument); err != nil || len(words) > 2 {
		return kit.WM.Toast("Give the profile to export, then the file to write.", wm.Warn, wm.DefaultToastTTL)
	}
	return kit.Open(Screen, atExportTo+argument)
}

// Exports the profile the words name to the file after it, otherwise to the folder icebath keeps exports in, saying where it went
func (p *profiles) exportTo(argument string) tea.Cmd {
	words, err := strs.Chat(argument)
	if err != nil || len(words) == 0 || len(words) > 2 {
		return p.hub.Fail("Give the profile to export, then the file to write.")
	}
	name, output := words[0].Text, ""
	if len(words) == 2 {
		output = words[1].Text
	}
	p.hub.Busy("Exporting " + name + "...")
	return tui.Call(p.hub, func() ([2]string, error) {
		exported, path, err := write(p.kit, p.service, name, output)
		return [2]string{exported, path}, err
	}, func(done [2]string) tea.Cmd {
		return p.hub.Done("Exported " + done[0] + " to " + filepath.Clean(done[1]) + ".")
	})
}
