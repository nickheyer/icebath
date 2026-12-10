package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// ErrNoEditor is returned when neither EDITOR, VISUAL, nor a fallback system editor is available.
var ErrNoEditor = lang.Errorf("No editor found. Set EDITOR to your preferred editor.")

// EditFile suspends the TUI to open path in the user's editor, resolving the editor off the UI loop.
// Non-zero editor exit codes are treated as success; done receives ErrNoEditor or any launch error on the UI loop.
func EditFile(ctx context.Context, path string, done func(err error) tea.Cmd) tea.Cmd {
	return Async(func() func() tea.Cmd {
		editor := term.Editor()
		if editor == "" {
			return func() tea.Cmd { return done(ErrNoEditor) }
		}
		// Build the command off the UI loop because resolving the binary hits disk.
		run := term.EditorCommand(ctx, editor, path)
		return func() tea.Cmd { return handOver(run, done) }
	})
}

// EditText writes text to a temporary file (mode 0600 inside a private directory), opens it in the user's editor, and removes it before invoking done.
// done runs on the UI loop with the resulting file contents or any error.
func EditText(ctx context.Context, name, text string, done func(edited string, err error) tea.Cmd) tea.Cmd {
	failed := func(err error) func() tea.Cmd {
		return func() tea.Cmd { return done("", err) }
	}
	return Async(func() func() tea.Cmd {
		editor := term.Editor()
		if editor == "" {
			return failed(ErrNoEditor)
		}
		folder, path, err := editable(name, text)
		if err != nil {
			return failed(err)
		}
		// Build the command off the UI loop because resolving the binary hits disk.
		run := term.EditorCommand(ctx, editor, path)
		return func() tea.Cmd {
			return handOver(run, func(ran error) tea.Cmd {
				return Async(func() func() tea.Cmd {
					data, err := os.ReadFile(path)
					os.RemoveAll(folder)
					switch {
					case ran != nil:
						return failed(ran)
					case err != nil:
						return failed(lang.Errorf("Could not read the edited file: %w", err))
					}
					return func() tea.Cmd { return done(string(data), nil) }
				})
			})
		}
	})
}

// EditBeside opens text in an editor inside a new terminal pane beside the current window.
// When the editor exits or its pane closes, the temporary directory is removed and done runs on the UI loop with the edited text.
func (k *Kit) EditBeside(name, text string, done func(edited string, err error) tea.Cmd) tea.Cmd {
	failed := func(err error) func() tea.Cmd {
		return func() tea.Cmd { return done("", err) }
	}
	return Async(func() func() tea.Cmd {
		editor := term.Editor()
		if editor == "" {
			return failed(ErrNoEditor)
		}
		folder, path, err := editable(name, text)
		if err != nil {
			return failed(err)
		}
		argv := append(term.EditorWords(editor), path)
		return func() tea.Cmd {
			return k.WM.OpenHere(k.TerminalProgram(argv, func(end cards.TerminalEnd) tea.Cmd {
				return Async(func() func() tea.Cmd {
					data, err := os.ReadFile(path)
					// Retry directory removal in case the editor still holds the file open briefly after the pane closes.
					fsx.Retry(func() error { return os.RemoveAll(folder) })
					switch {
					case end.Err != nil:
						return failed(lang.Errorf("The editor did not start: %w", end.Err))
					case err != nil:
						return failed(lang.Errorf("Could not read the edited file: %w", err))
					}
					return func() tea.Cmd { return done(string(data), nil) }
				})
			}))
		}
	})
}

// editable creates a private temporary directory containing a file named filepath.Base(name) with text, cleaning up on failure.
func editable(name, text string) (folder, path string, err error) {
	if folder, err = os.MkdirTemp("", "icebath-edit-"); err != nil {
		return "", "", lang.Errorf("Could not create the file for editing: %w", err)
	}
	path = filepath.Join(folder, filepath.Base(name))
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		os.RemoveAll(folder)
		return "", "", lang.Errorf("Could not write the file for editing: %w", err)
	}
	return folder, path, nil
}

// handOver transfers terminal control to run via tty.Exec and dispatches done on the UI loop with any start error.
func handOver(run *exec.Cmd, done func(err error) tea.Cmd) tea.Cmd {
	return tty.Exec(run, func(err error) tea.Msg {
		if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
			err = lang.Errorf("The editor did not start: %w", err)
		} else {
			err = nil
		}
		return applyMsg(func() tea.Cmd { return done(err) })
	})
}
