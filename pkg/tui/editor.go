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

// Why nothing was opened in an editor: none is set and none of the usual ones is on this machine
var ErrNoEditor = lang.Errorf("No editor found. Set EDITOR to your preferred editor.")

// Opens the file in the user's editor with the terminal handed over to it, the editor found off the UI loop. done runs on the UI loop once
// the editor is back, with ErrNoEditor when there is none and why it did not start when it could not. An editor that ends with a status of
// its own still ran
func EditFile(ctx context.Context, path string, done func(err error) tea.Cmd) tea.Cmd {
	return Async(func() func() tea.Cmd {
		editor := term.Editor()
		if editor == "" {
			return func() tea.Cmd { return done(ErrNoEditor) }
		}
		// The command is made here, as making it looks for the editor's program on the disk
		run := term.EditorCommand(ctx, editor, path)
		return func() tea.Cmd { return handOver(run, done) }
	})
}

// Opens the text in the user's editor, in a file of the name made off the UI loop in a folder of its own that only its owner can read.
// done runs on the UI loop once the editor is back, with what the file holds then, the folder gone, or why the text could not be edited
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
		// The command is made here, as making it looks for the editor's program on the disk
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

// Opens the text in the user's editor in a terminal window beside what they work in, which stays on the screen and goes on while they
// edit, such as the list of the actions while the keys of the keymap are edited: in a file of the name made off the UI loop in a folder of
// its own that only its owner can read. done runs on the UI loop once the editor ended or its window was closed, with what the file holds
// then, the folder gone, or why the text could not be edited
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
					// An editor whose window was closed while it ran may hold its file a moment longer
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

// Makes the file an editor is opened on: of the name, holding the text, in a folder of its own that only its owner can read. The folder and
// the file's path, or why it could not be made, nothing left behind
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

// Runs the command of the editor on its file with the terminal handed over to it, done told on the UI loop once it is back. The program's
// own terminal stage hands the terminal over: it stops drawing, gives the screen and the modes back and lets the editor read and write the
// terminal itself, then takes all of it again. The callback of the handover runs on the UI loop, so it only hands done over to it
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
