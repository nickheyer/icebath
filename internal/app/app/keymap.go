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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// keymapFile is the file that /keys export writes in the window's working folder when the command has no file argument
const keymapFile = "icebath-keys.yaml"

// editKeys answers /keys edit: it opens the keymap as a file in the user's editor, in a terminal window beside the user's work, so the
// current keys stay visible while the user edits the file. The file lists every action under the place where it works, with its keys and
// a description. Once the editor closes, every key in the file takes effect at once and the app saves the keys, or no key takes effect
// and the app lists each problem
func editKeys(kit *tui.Kit, settings configv1connect.ConfigServiceClient) tea.Cmd {
	return kit.EditBeside("keys.yaml", string(kit.Env.Keys.File(false)), func(edited string, err error) tea.Cmd {
		if err != nil {
			return kit.WM.Toast("The keymap could not be opened in your editor. "+strs.Full(lang.Reason(err)), wm.Error, wm.DefaultToastTTL)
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

// importKeys answers /keys import <file>: every key in the keymap file takes effect at once and the app saves the keys, or no key takes
// effect and the app lists each problem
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

// keymapPath returns the full keymap file path to write or read. A path that starts with ~ resolves under the home folder, a full path
// stays unchanged, and any other path resolves in the window's working folder
func keymapPath(kit *tui.Kit, named string) string {
	path := fsx.ExpandHome(named)
	if !filepath.IsAbs(path) {
		path = filepath.Join(kit.Env.WorkDir(), path)
	}
	return path
}

// takeKeymap applies the keys in the keymap and saves them, and shows the result: the number of actions that changed, or each problem in
// the keymap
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
