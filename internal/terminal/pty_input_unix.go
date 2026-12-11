//go:build !windows

package terminal

import (
	"sync"

	"golang.org/x/sys/unix"
)

// ptyInput is what was typed into one PTY, replayed through its line discipline. In canonical mode one end-of-file at the start of a
// line makes the reader's read return 0, but after a partial line it only hands the pending bytes over and the reader blocks again, so a
// second end-of-file is what reports end of input. Whether a line is pending depends on the edits and on the terminal's own settings
// (erase and kill characters, ICRNL, IGNCR), so each write is replayed through the settings in force when it is sent.
type ptyInput struct {
	// Covers writing a chunk and replaying it, and deciding and sending end-of-file, so the reader's query replies and stdin writes are
	// recorded in the order the terminal received them.
	mu sync.Mutex
	// Pending edit buffer, tracked while known; once the settings could not be read, a close sends one end-of-file.
	line  []byte
	known bool
	// A literal-next is waiting for its byte, which may come in a later write.
	lnext bool
}

// edit is what canonical input processing does with one input byte.
type edit uint8

const (
	editAdd edit = iota
	editEnd
	editKill
	editSkip
	editErase
	editWerase
	editLnext
)

// ptyAttrs returns the PTY's terminal settings, or false when they cannot be read.
func (p *ptyProc) ptyAttrs() (*unix.Termios, bool) {
	tio, err := unix.IoctlGetTermios(int(p.master.Fd()), termiosRequest)
	return tio, err == nil
}

// record replays raw through the line discipline the PTY has now, keeping its pending edit buffer and a pending literal-next. The last
// byte alone does not say whether a line is pending: an erased character leaves the buffer empty, and IGNCR drops a trailing CR. Called
// under p.input.mu.
func (p *ptyProc) record(raw []byte) {
	if len(raw) == 0 {
		return
	}
	in := &p.input
	tio, ok := p.ptyAttrs()
	switch {
	case !ok:
		in.line, in.known, in.lnext = nil, false, false
	case uint64(tio.Lflag)&unix.ICANON == 0:
		// Raw mode: every byte is readable at once and nothing pends.
		in.line, in.known, in.lnext = in.line[:0], true, false
	case in.known:
		in.lnext = canonicalFeed(&in.line, raw, tio, in.lnext)
	}
}

// eofsNeeded returns how many end-of-file characters end the reader's input: a pending literal-next takes the first as data, a pending
// line takes one to be handed over, and one more then reports end of input. Called under p.input.mu.
func (p *ptyProc) eofsNeeded() int {
	in := &p.input
	if !in.known || len(in.line) == 0 && !in.lnext {
		return 1
	}
	tio, ok := p.ptyAttrs()
	if !ok || uint64(tio.Lflag)&unix.ICANON == 0 {
		return 1
	}
	if in.lnext {
		return 3
	}
	return 2
}

// canonicalFeed applies raw to line as POSIX canonical input processing would, in the order Linux's n_tty applies it, and returns whether
// a literal-next still waits for its byte.
func canonicalFeed(line *[]byte, raw []byte, tio *unix.Termios, literal bool) bool {
	iflag, lflag := uint64(tio.Iflag), uint64(tio.Lflag)
	actions := controlActions(iflag, lflag, tio.Cc[:])
	wide := iflag&ptyIUTF8 != 0
	for _, c := range raw {
		if iflag&unix.ISTRIP != 0 {
			c &= 0x7f
		}
		if literal {
			// The byte after a literal-next is data, unmapped.
			literal = false
			*line = append(*line, c)
			continue
		}
		mapped, skip := mapLineEnd(iflag, c)
		action := actions[mapped]
		if skip {
			action = editSkip
		}
		switch action {
		case editLnext:
			literal = true
		case editAdd:
			*line = append(*line, mapped)
		case editEnd, editKill:
			// An end hands the line to the reader; a kill, or a signal that flushes, discards it.
			*line = (*line)[:0]
		case editErase:
			eraseChar(line, wide)
		case editWerase:
			if ptyLinuxWords {
				eraseWordLinux(line, wide)
			} else {
				eraseWordBSD(line)
			}
		}
	}
	return literal
}

// controlActions maps each control byte the settings define to its edit; later rows win, as n_tty checks flow and signal characters
// first.
func controlActions(iflag, lflag uint64, cc []uint8) *[256]edit {
	type row struct {
		index  int
		action edit
	}
	rows := []row{{unix.VEOF, editEnd}, {unix.VEOL, editEnd}, {unix.VKILL, editKill}, {unix.VERASE, editErase}}
	if lflag&unix.IEXTEN != 0 {
		rows = append(rows, row{unix.VEOL2, editEnd}, row{unix.VWERASE, editWerase}, row{unix.VLNEXT, editLnext})
	}
	if lflag&unix.ISIG != 0 {
		// A signal character flushes the pending line unless NOFLSH is set.
		signal := editKill
		if lflag&unix.NOFLSH != 0 {
			signal = editSkip
		}
		rows = append(rows, row{unix.VINTR, signal}, row{unix.VQUIT, signal}, row{unix.VSUSP, signal})
	}
	if iflag&unix.IXON != 0 {
		rows = append(rows, row{unix.VSTART, editSkip}, row{unix.VSTOP, editSkip})
	}
	actions := new([256]edit)
	actions['\n'] = editEnd
	for _, r := range rows {
		if r.index >= len(cc) {
			continue
		}
		if value := cc[r.index]; value != 0 && value != ptyVdisable {
			actions[value] = r.action
		}
	}
	return actions
}

// mapLineEnd applies IGNCR, ICRNL and INLCR to c, reporting true when the byte is dropped.
func mapLineEnd(iflag uint64, c byte) (byte, bool) {
	switch {
	case c == '\r' && iflag&unix.IGNCR != 0:
		return c, true
	case c == '\r' && iflag&unix.ICRNL != 0:
		return '\n', false
	case c == '\n' && iflag&unix.INLCR != 0:
		return '\r', false
	}
	return c, false
}

// eraseChar erases the last character of line; with IUTF8 the whole multibyte character goes.
func eraseChar(line *[]byte, wide bool) {
	b := *line
	for wide && len(b) > 0 && b[len(b)-1]&0xc0 == 0x80 {
		b = b[:len(b)-1]
	}
	if len(b) > 0 {
		b = b[:len(b)-1]
	}
	*line = b
}

// eraseWordLinux erases as n_tty's word erase does: back over non-word characters, then the word. Letters, digits and '_' make a word,
// by the kernel's Latin-1 test, so punctuation is a boundary, and part of a multibyte character is never erased alone.
func eraseWordLinux(line *[]byte, wide bool) {
	b := *line
	seen := false
	for len(b) > 0 {
		start := len(b) - 1
		for wide && start > 0 && b[start]&0xc0 == 0x80 {
			start--
		}
		if wide && b[start]&0xc0 == 0x80 {
			break
		}
		c := b[start]
		word := c < 0x80 && (c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_') || c >= 0xc0 && c != 0xd7 && c != 0xf7
		if !word && seen {
			break
		}
		seen = seen || word
		b = b[:start]
	}
	*line = b
}

// eraseWordBSD erases as BSD and macOS word erase does without ALTWERASE: back over blanks, then to the previous space or tab.
func eraseWordBSD(line *[]byte) {
	b := *line
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	for len(b) > 0 && b[len(b)-1] != ' ' && b[len(b)-1] != '\t' {
		b = b[:len(b)-1]
	}
	*line = b
}
