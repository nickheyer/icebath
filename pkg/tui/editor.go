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

// ErrNoEditor reports that no editor is available: EDITOR and VISUAL are unset, and none of the usual editors is on this machine.
var ErrNoEditor = lang.Errorf("No editor found. Set EDITOR to your preferred editor.")

// EditFile opens the file in the user's editor and gives the editor the terminal. It looks up the editor off the UI loop. done runs on the
// UI loop after the editor exits, with ErrNoEditor when no editor is found, or with the start error when the editor could not start. An
// editor that exits with a nonzero status still counts as a successful run, so done gets nil.
func EditFile(ctx context.Context, path string, done func(err error) tea.Cmd) tea.Cmd {
	return Async(func() func() tea.Cmd {
		editor := term.Editor()
		if editor == "" {
			return func() tea.Cmd { return done(ErrNoEditor) }
		}
		// The command is built here, off the UI loop, because building it looks up the editor program on disk.
		run := term.EditorCommand(ctx, editor, path)
		return func() tea.Cmd { return handOver(run, done) }
	})
}

// EditText opens the text in the user's editor. It writes the text off the UI loop to a file with the given name in a new folder that only
// the owner can read. done runs on the UI loop after the editor exits, with the edited file contents, or with the error that kept the text
// from being edited. EditText removes the folder before done runs.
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
		// The command is built here, off the UI loop, because building it looks up the editor program on disk.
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

// EditBeside opens the text in the user's editor in a terminal window beside the user's current window, which stays on screen and keeps
// running while the user edits, for example the action list while the user edits the keymap keys. It writes the text off the UI loop to a
// file with the given name in a new folder that only the owner can read. done runs on the UI loop after the editor exits or its window
// closes, with the edited file contents, or with the error that kept the text from being edited. EditBeside removes the folder before done
// runs.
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
					// When the user closes the window while the editor runs, the editor can keep its file open a moment longer,
					// so the removal retries.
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

// editable creates the file for an editor to open. The file takes the last path element of name and contains text, and it sits in a new
// folder that only the owner can read. editable returns the folder and the file path, or an error, and leaves nothing behind when it fails.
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

// handOver runs the editor command on its file and gives the editor the terminal, and done runs on the UI loop after the editor exits. The
// tty program performs the handover: it stops drawing, releases the screen and the terminal modes, lets the editor read and write the
// terminal directly, and then reclaims the terminal. The program calls the handover callback inside its own update, so the callback only
// wraps done in a message for the kit to run on the UI loop. A start failure reaches done as an error, and an editor exit status does not.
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
