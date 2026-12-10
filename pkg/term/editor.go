package term

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Editor returns the configured editor from EDITOR or VISUAL, or the first fallback binary found on PATH.
// Because it searches PATH, callers should invoke it outside the UI loop.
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

// EditorWords splits editor into executable and arguments.
// It uses POSIX shell splitting on Unix so quoted paths with spaces stay intact, and whitespace splitting on Windows.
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

// EditorCommand builds an *exec.Cmd to open path with editor using the host terminal environment.
func EditorCommand(ctx context.Context, editor, path string) *exec.Cmd {
	words := EditorWords(editor)
	cmd := exec.CommandContext(ctx, words[0], append(words[1:], path)...)
	cmd.Env = os.Environ()
	return cmd
}
