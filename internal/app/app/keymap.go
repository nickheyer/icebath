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

// keymapFile is the default filename for /keys export when no path is given.
const keymapFile = "icebath-keys.yaml"

// editKeys handles /keys edit by opening the keymap in an external editor and applying changes on exit.
func editKeys(kit *tui.Kit, settings configv1connect.ConfigServiceClient) tea.Cmd {
	return kit.EditBeside("keys.yaml", string(kit.Env.Keys.File(false)), func(edited string, err error) tea.Cmd {
		if err != nil {
			return kit.WM.Toast("Could not open keymap in editor: "+strs.Full(lang.Reason(err)), wm.Error, wm.DefaultToastTTL)
		}
		return takeKeymap(kit, settings, []byte(edited), "your editor")
	})
}

// exportKeys handles /keys export [file] by writing non-default keybindings to disk.
func exportKeys(kit *tui.Kit, named string) tea.Cmd {
	path := keymapPath(kit, cmp.Or(named, keymapFile))
	file := kit.Env.Keys.File(true)
	return tui.Async(func() func() tea.Cmd {
		err := fsx.Write(path, file, 0o600)
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not export shortcuts to "+filepath.Clean(path)+": "+strs.Full(err.Error()), wm.Error, wm.DefaultToastTTL)
			}
			return kit.WM.Toast("Exported customized shortcuts to "+filepath.Clean(path)+".", wm.Success, wm.DefaultToastTTL)
		}
	})
}

// importKeys handles /keys import <file> by reading and applying a keymap file.
func importKeys(kit *tui.Kit, settings configv1connect.ConfigServiceClient, named string) tea.Cmd {
	path := keymapPath(kit, named)
	return tui.Async(func() func() tea.Cmd {
		file, err := os.ReadFile(path)
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not read keymap "+filepath.Clean(path)+": "+strs.Full(err.Error()), wm.Error, wm.DefaultToastTTL)
			}
			return takeKeymap(kit, settings, file, filepath.Clean(path))
		}
	})
}

// keymapPath resolves a keymap path, expanding ~ and anchoring relative paths to the working directory.
func keymapPath(kit *tui.Kit, named string) string {
	path := fsx.ExpandHome(named)
	if !filepath.IsAbs(path) {
		path = filepath.Join(kit.Env.WorkDir(), path)
	}
	return path
}

// takeKeymap parses, applies, and persists keymap bytes, then displays a summary or validation errors.
func takeKeymap(kit *tui.Kit, settings configv1connect.ConfigServiceClient, file []byte, from string) tea.Cmd {
	changed, err := kit.Env.Keys.Read(file)
	switch {
	case err != nil:
		var wrong []string
		for _, line := range strings.Split(err.Error(), "\n") {
			wrong = append(wrong, strs.Full(strs.Capital(strings.TrimPrefix(line, "keys: "))))
		}
		return kit.WM.Toast("Keymap from "+from+" has errors. No shortcuts changed. "+strings.Join(wrong, " "), wm.Error,
			wm.DefaultToastTTL)
	case changed == 0:
		return kit.WM.Toast("No shortcut changes in keymap from "+from+".", wm.Info, wm.DefaultToastTTL)
	}
	return tea.Batch((&bindings{kit: kit, settings: settings}).save(), kit.WM.Toast("Imported shortcuts for "+strs.Count(changed, "action")+" from "+
		from+".", wm.Success, wm.DefaultToastTTL))
}
