package app

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap file /keys export writes where it is given no other, in the folder the window works in
const keymapFile = "icebath-keys.yaml"

// /keys edit: the keymap as a file in the user's editor, every action under where it works with its keys and what it does, in a terminal
// window beside what the user works in, so the keys in force stay to be read while the file is edited. Once the editor closes, the keys
// the file gives are taken all at once and saved, or none of them, with each thing that can't be taken said
func editKeys(kit *tui.Kit, settings configv1connect.ConfigServiceClient) tea.Cmd {
	return kit.EditBeside("keys.yaml", string(kit.Env.Keys.File(false)), func(edited string, err error) tea.Cmd {
		if err != nil {
			return kit.WM.Toast("The keymap could not be opened in your editor. "+strs.Full(tui.Reason(err)), wm.Error, wm.DefaultToastTTL)
		}
		return takeKeymap(kit, settings, []byte(edited), "your editor")
	})
}

// exportKeys answers /keys export [file]: it writes the keys that differ from their defaults to a keymap file, which /keys import reads on
// another computer. Without a file it writes icebath-keys.yaml in the window's working folder, and the result shows the file's full path.
func exportKeys(kit *tui.Kit, named string) tea.Cmd {
	path := keymapPath(kit, cmp.Or(named, keymapFile))
	file := kit.Env.Keys.File(true)
	return tui.Async(func() func() tea.Cmd {
		err := fsx.Write(path, file, 0o600)
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Your shortcuts were not exported to "+filepath.Clean(path)+". "+strs.Full(err.Error()), wm.Error, wm.DefaultToastTTL)
			}
			return kit.WM.Toast("Exported your changed shortcuts to "+filepath.Clean(path)+".", wm.Success, wm.DefaultToastTTL)
		}
	})
}

// /keys import <file>: the keys a keymap file gives taken all at once and saved, or none of them, with each thing that can't be taken said
func importKeys(kit *tui.Kit, settings configv1connect.ConfigServiceClient, named string) tea.Cmd {
	path := keymapPath(kit, named)
	return tui.Async(func() func() tea.Cmd {
		file, err := os.ReadFile(path)
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("The keymap "+filepath.Clean(path)+" could not be read. "+strs.Full(err.Error()), wm.Error, wm.DefaultToastTTL)
			}
			return takeKeymap(kit, settings, file, filepath.Clean(path))
		}
	})
}

// The file a keymap is written to or read from: from the home with ~, whole, or in the folder the window works in
func keymapPath(kit *tui.Kit, named string) string {
	path := fsx.ExpandHome(named)
	if !filepath.IsAbs(path) {
		path = filepath.Join(kit.Env.WorkDir(), path)
	}
	return path
}

// Takes the keys the keymap gives and saves them, saying what came of it: how many actions changed, or each thing that can't be taken
func takeKeymap(kit *tui.Kit, settings configv1connect.ConfigServiceClient, file []byte, from string) tea.Cmd {
	changed, err := kit.Env.Keys.Read(file)
	switch {
	case err != nil:
		var wrong []string
		for _, line := range strings.Split(err.Error(), "\n") {
			wrong = append(wrong, strs.Full(strs.Capital(strings.TrimPrefix(line, "keys: "))))
		}
		return kit.WM.Toast("No shortcuts were changed because the keymap from "+from+" has errors. "+strings.Join(wrong, " "), wm.Error,
			wm.DefaultToastTTL)
	case changed == 0:
		return kit.WM.Toast("The keymap from "+from+" did not change any shortcuts.", wm.Info, wm.DefaultToastTTL)
	}
	return tea.Batch((&bindings{kit: kit, settings: settings}).save(), kit.WM.Toast("Imported shortcuts for "+strs.Count(changed, "action")+" from "+
		from+".", wm.Success, wm.DefaultToastTTL))
}
