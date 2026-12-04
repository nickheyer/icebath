package term

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Editor a person set in EDITOR or VISUAL, otherwise the first of the usual ones found on this machine, empty when there is none. It looks
// through PATH, so the app calls it off the UI loop
func Editor() string {
	for _, name := range []string{"EDITOR", "VISUAL"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	candidates := []string{"nano", "vim", "vi", "code", "notepad"}
	if runtime.GOOS == "windows" {
		candidates = []string{"notepad", "code", "vim", "vi", "nano"}
	}
	for _, candidate := range candidates {
		if _, err := exec.LookPath(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// Words of the editor a person set, its program first, so one set with flags, such as code -w, runs with them: as a shell splits them
// outside Windows, so a quoted path with spaces stays one word, as git and other programs read EDITOR, and at spaces on Windows, where a
// backslash separates folders
func EditorWords(editor string) []string {
	words := strings.Fields(editor)
	if runtime.GOOS != "windows" {
		if split, err := strs.Shell(editor); err == nil && len(split) > 0 {
			words = split
		}
	}
	if len(words) == 0 {
		words = []string{editor}
	}
	return words
}

// Command that runs the editor on the file with the words it was set with. The editor is the user's own, run in their terminal, so it
// starts with the environment of the terminal icebath was started in, which carries no profile's variables
func EditorCommand(ctx context.Context, editor, path string) *exec.Cmd {
	words := EditorWords(editor)
	cmd := exec.CommandContext(ctx, words[0], append(words[1:], path)...)
	cmd.Env = os.Environ()
	return cmd
}
