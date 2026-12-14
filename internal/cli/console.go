package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ANSI color codes for console output.
const (
	Cyan   = "\033[36m"
	Green  = "\033[32m"
	Yellow = "\033[33m"
	Red    = "\033[31m"
	Dim    = "\033[2m"
	Bold   = "\033[1m"
	Gray   = "\033[90m"
	Reset  = "\033[0m"
)

// Exit is an error with a command exit code when output has already been printed.
type Exit int

func (e Exit) Error() string { return "" }

func (e Exit) ExitCode() int { return int(e) }

// Line represents a single line read from input or an error.
type Line struct {
	Text string
	Err  error
}

// Console handles terminal I/O with color output, line-buffered input, masked secrets, and single-reader coordination.
type Console struct {
	ctx     context.Context
	out     io.Writer
	in      *bufio.Reader
	color   bool
	tty     bool
	outTTY  bool
	pending chan Line
}

func NewConsole(cmd *cobra.Command) *Console {
	return console(cmd.Context(), cmd.OutOrStdout(), cmd.InOrStdin())
}

// Terminal returns a Console bound to os.Stdout and os.Stdin.
func Terminal(ctx context.Context) *Console {
	return console(ctx, os.Stdout, os.Stdin)
}

func console(ctx context.Context, out io.Writer, in io.Reader) *Console {
	if ctx == nil {
		ctx = context.Background()
	}
	_, noColor := os.LookupEnv("NO_COLOR")
	outTTY := out == os.Stdout && term.IsTerminal(os.Stdout.Fd())
	return &Console{ctx: ctx, out: out, in: bufio.NewReader(in), color: outTTY && !noColor, outTTY: outTTY,
		tty: in == os.Stdin && term.IsTerminal(os.Stdin.Fd())}
}

// Interactive reports whether stdin is a terminal.
func (c *Console) Interactive() bool { return c.tty }

// Attended reports whether both stdin and stdout are terminals.
func (c *Console) Attended() bool { return c.tty && c.outTTY }

// Out returns the console's output writer.
func (c *Console) Out() io.Writer { return c.out }

// Colored reports whether ANSI color output is enabled.
func (c *Console) Colored() bool { return c.color }

// Paint wraps text in ANSI codes when color is enabled.
func (c *Console) Paint(text string, codes ...string) string {
	if !c.color {
		return text
	}
	return Painted(text, codes...)
}

// Painted wraps text in ANSI codes unconditionally.
func Painted(text string, codes ...string) string {
	if len(codes) == 0 {
		return text
	}
	return strings.Join(codes, "") + text + Reset
}

// Say prints a line styled with codes.
func (c *Console) Say(text string, codes ...string) { fmt.Fprintln(c.out, c.Paint(text, codes...)) }

func (c *Console) Blank() { fmt.Fprintln(c.out) }

// Info, Success, Warning, and Failure print indented status lines.
func (c *Console) Info(text string)    { c.Say("  "+text, Dim) }
func (c *Console) Success(text string) { c.Say("  ✓ "+text, Green) }
func (c *Console) Warning(text string) { c.Say("  ⚠ "+text, Yellow) }
func (c *Console) Failure(text string) { c.Say("  ✗ "+text, Red) }

// Fail prints text in red and returns Exit(1).
func (c *Console) Fail(text string) error {
	c.Say(text, Red)
	return Exit(1)
}

// YesNo formats a boolean as green "Yes" or dimmed "No".
func (c *Console) YesNo(on bool) string {
	if on {
		return c.Paint("Yes", Green)
	}
	return c.Paint("No", Dim)
}

// OnOff formats a boolean as green "On" or dimmed "Off".
func (c *Console) OnOff(on bool) string {
	if on {
		return c.Paint("On", Green)
	}
	return c.Paint("Off", Dim)
}

// Tick returns a green check mark.
func (c *Console) Tick() string { return c.Paint("✓", Green) }

// Step prints a numbered wizard step heading.
func (c *Console) Step(n int, title string) {
	c.Blank()
	fmt.Fprintln(c.out, c.Paint("Step "+strs.Number(float64(n)), Bold)+"  "+title)
}

// start begins an async line read, or returns the in-flight read channel.
func (c *Console) start(secret bool) chan Line {
	if c.pending != nil {
		return c.pending
	}
	ch := make(chan Line, 1)
	c.pending = ch
	go func() {
		if secret && c.tty {
			text, err := c.masked()
			fmt.Fprintln(c.out)
			ch <- Line{Text: text, Err: err}
			return
		}
		text, err := c.in.ReadString('\n')
		if err == io.EOF && text != "" {
			err = nil
		}
		ch <- Line{Text: strings.TrimRight(text, "\r\n"), Err: err}
	}()
	return ch
}

// masked reads a line from the terminal, echoing "*" per character or falling back to no-echo ReadPassword.
func (c *Console) masked() (string, error) {
	fd := os.Stdin.Fd()
	state, err := term.MakeRaw(fd)
	if err != nil {
		data, err := term.ReadPassword(fd)
		return string(data), err
	}
	var restoreOnce sync.Once
	restore := func() { restoreOnce.Do(func() { _ = term.Restore(fd, state) }) }
	stopRestore := context.AfterFunc(c.ctx, restore)
	defer func() {
		stopRestore()
		restore()
	}()
	var typed []rune
	var pending []byte
	// Escape sequence parser state: 0 = normal, 1 = after ESC, 2 = inside CSI/SS3.
	escape := 0
	one := make([]byte, 1)
	for {
		if _, err := os.Stdin.Read(one); err != nil {
			return "", err
		}
		b := one[0]
		switch {
		case escape == 1:
			escape = 0
			if b == '[' || b == 'O' {
				escape = 2
			}
			continue
		case escape == 2:
			if b >= 0x40 && b <= 0x7e {
				escape = 0
			}
			continue
		}
		switch {
		case b == '\r' || b == '\n':
			return string(typed), nil
		case b == 3:
			return "", errors.New("interrupted")
		case b == 4 && len(typed) == 0:
			return "", io.EOF
		case b == 0x7f || b == 0x08:
			if len(typed) > 0 {
				typed = typed[:len(typed)-1]
				fmt.Fprint(c.out, "\b \b")
			}
		case b == 0x1b:
			escape = 1
		case b < 0x20:
		default:
			pending = append(pending, b)
			if !utf8.FullRune(pending) {
				continue
			}
			if r, _ := utf8.DecodeRune(pending); r != utf8.RuneError {
				typed = append(typed, r)
				fmt.Fprint(c.out, "*")
			}
			pending = pending[:0]
		}
	}
}

// read prints prompt and waits for a line, returning false on EOF, error, or context cancellation.
func (c *Console) read(prompt string, secret bool) (string, bool) {
	fmt.Fprint(c.out, prompt)
	ch := c.start(secret)
	select {
	case got := <-ch:
		c.pending = nil
		return got.Text, got.Err == nil
	case <-c.ctx.Done():
		c.Blank()
		return "", false
	}
}

// Context returns the console's context.
func (c *Console) Context() context.Context { return c.ctx }

// Await prints prompt and returns the line channel without blocking; call Took after consuming a value.
func (c *Console) Await(prompt string) <-chan Line {
	fmt.Fprint(c.out, prompt)
	return c.start(false)
}

// Took clears the pending read handle after consuming a line from Await.
func (c *Console) Took() { c.pending = nil }

// Input reads a line after prompt, returning false on EOF or cancellation.
func (c *Console) Input(prompt string) (string, bool) { return c.read(prompt, false) }

// Answer reads a trimmed line after prompt, returning false on EOF or cancellation.
func (c *Console) Answer(prompt string) (string, bool) {
	value, ok := c.read(prompt, false)
	return strings.TrimSpace(value), ok
}

// Secret reads a line after prompt without echoing characters when stdin is a terminal.
func (c *Console) Secret(prompt string) (string, bool) {
	if !c.tty {
		fmt.Fprintln(c.out, c.Paint("⚠ What you type next may appear on screen.", Yellow))
	}
	return c.read(prompt, true)
}

// Confirm prompts for a yes/no answer with a y/N hint, returning def on empty input, EOF, or cancellation.
func (c *Console) Confirm(question string, def bool) bool {
	return c.Agree(question+" ["+hint(def)+"] ", def)
}

// Ask prompts for a wizard-style yes/no confirmation.
func (c *Console) Ask(question string, def bool) bool {
	return c.Agree(c.Paint("  "+question+" ["+hint(def)+"]: ", Yellow), def)
}

// Agree prompts with prompt and returns def on empty input or EOF, and false when interrupted by context cancellation.
func (c *Console) Agree(prompt string, def bool) bool {
	value, ok := c.Input(prompt)
	if !ok {
		if c.ctx.Err() != nil {
			return false
		}
		c.Blank()
		return def
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return def
	case "y", "yes":
		return true
	}
	return false
}

// hint returns the Y/n or y/N prompt suffix.
func hint(def bool) string {
	if def {
		return "Y/n"
	}
	return "y/N"
}

// Prompt reads a wizard-style trimmed answer, returning def on empty input or cancellation.
func (c *Console) Prompt(question, def string, secret bool) string {
	shown := "  " + question
	if def != "" && !secret {
		shown += " [" + def + "]"
	}
	value, ok := c.read(c.Paint(shown+": ", Yellow), secret)
	if !ok {
		return def
	}
	if value = strings.TrimSpace(value); value == "" {
		return def
	}
	return value
}

// Choose displays a numbered list and returns the selected 0-based index, or false if canceled.
func (c *Console) Choose(title string, items []string) (int, bool) {
	c.Blank()
	c.Say("  "+title, Cyan, Bold)
	for i, item := range items {
		fmt.Fprintf(c.out, "  %3d  %s\n", i+1, item)
	}
	for {
		value, ok := c.Input(c.Paint("  Enter a number, or press Enter to quit: ", Yellow))
		value = strings.ToLower(strings.TrimSpace(value))
		if !ok || value == "" || value == "q" {
			return 0, false
		}
		if n, err := strconv.Atoi(value); err == nil && n >= 1 && n <= len(items) {
			return n - 1, true
		}
		c.Failure("Enter a number from 1 to " + strs.Number(float64(len(items))) + ".")
	}
}

// Checklist displays a multi-select list and returns selected indices, or the original selection if canceled.
func (c *Console) Checklist(title string, items []string, selected map[int]bool) map[int]bool {
	picked := map[int]bool{}
	for i, on := range selected {
		if on {
			picked[i] = true
		}
	}
	for {
		c.Blank()
		c.Say("  "+title, Cyan, Bold)
		for i, item := range items {
			mark := "[ ]"
			if picked[i] {
				mark = c.Paint("[x]", Green)
			}
			fmt.Fprintf(c.out, "  %3d %s %s\n", i+1, mark, item)
		}
		value, ok := c.Input(c.Paint("  Enter numbers (e.g. 1 3-5) to toggle, a for all, n for none, Enter to accept, or q to cancel: ", Yellow))
		value = strings.ToLower(strings.TrimSpace(value))
		switch {
		case !ok || value == "q":
			return selected
		case value == "":
			return picked
		case value == "a":
			for i := range items {
				picked[i] = true
			}
			continue
		case value == "n":
			clear(picked)
			continue
		}
		for word := range strings.FieldsFuncSeq(value, func(r rune) bool { return r == ' ' || r == ',' }) {
			from, to, ranged := strings.Cut(word, "-")
			a, errA := strconv.Atoi(from)
			b, errB := a, error(nil)
			if ranged {
				b, errB = strconv.Atoi(to)
			}
			if errA != nil || errB != nil || a < 1 || b > len(items) || a > b {
				c.Failure(fmt.Sprintf("%q is not a valid number or range.", word))
				continue
			}
			for i := a - 1; i < b; i++ {
				picked[i] = !picked[i]
			}
		}
	}
}

// Picked returns selected indices in sorted ascending order.
func Picked(set map[int]bool) []int {
	var out []int
	for i, on := range set {
		if on {
			out = append(out, i)
		}
	}
	slices.Sort(out)
	return out
}

// Index prompts for a 1-based integer in [1, count], optionally allowing 0 on empty input.
func (c *Console) Index(prompt string, count int, empty bool, emptyLine string) (int, bool) {
	for {
		value, ok := c.Input(prompt)
		if !ok {
			return 0, false
		}
		value = strings.TrimSpace(value)
		if value == "" {
			if empty {
				return 0, true
			}
			if emptyLine != "" {
				c.Say(emptyLine, Red)
			}
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			c.Say("  Enter a number.", Red)
			continue
		}
		if n >= 1 && n <= int64(count) {
			return int(n), true
		}
		c.Say("  Enter a number from 1 to "+strs.Number(float64(count))+".", Red)
	}
}

// Width returns the visible character width of text excluding ANSI escape codes.
func Width(text string) int {
	return utf8.RuneCountInString(ansi.Strip(text))
}

// Pad right-pads text with spaces to visible width n.
func Pad(text string, n int) string {
	if w := Width(text); w < n {
		return text + strings.Repeat(" ", n-w)
	}
	return text
}

// Table prints headers and rows with column widths sized to fit.
func (c *Console) Table(headers []string, rows [][]string) {
	widths := make([]int, len(headers))
	for i, header := range headers {
		widths[i] = Width(header)
	}
	for _, row := range rows {
		for i, cell := range row {
			if i < len(widths) {
				widths[i] = max(widths[i], Width(cell))
			}
		}
	}
	cells := func(row []string, header bool) string {
		parts := make([]string, len(widths))
		for i := range widths {
			cell := ""
			if i < len(row) {
				cell = row[i]
			}
			if header {
				cell = c.Paint(cell, Bold)
			}
			parts[i] = Pad(cell, widths[i])
		}
		return strings.TrimRight("  "+strings.Join(parts, "  "), " ")
	}
	fmt.Fprintln(c.out, cells(headers, true))
	rule := make([]string, len(widths))
	for i, w := range widths {
		rule[i] = strings.Repeat("─", w)
	}
	fmt.Fprintln(c.out, c.Paint("  "+strings.Join(rule, "  "), Dim))
	for _, row := range rows {
		fmt.Fprintln(c.out, cells(row, false))
	}
}

// Pairs prints two-column key/value rows inside a titled panel.
func (c *Console) Pairs(title string, rows [][2]string) {
	labels := 0
	for _, row := range rows {
		labels = max(labels, Width(row[0]))
	}
	var lines []string
	for _, row := range rows {
		lines = append(lines, c.Paint(Pad(row[0], labels), Bold)+"  "+row[1])
	}
	c.Panel(title, lines...)
}

// Panel prints lines inside a bordered cyan box with an optional title.
func (c *Console) Panel(title string, lines ...string) {
	inner := Width(title) + 2
	for _, l := range lines {
		inner = max(inner, Width(l))
	}
	top := "─ " + title + " "
	if title == "" {
		top = ""
	}
	fmt.Fprintln(c.out, c.Paint("╭"+top+strings.Repeat("─", inner+2-Width(top))+"╮", Cyan))
	for _, l := range lines {
		fmt.Fprintln(c.out, c.Paint("│", Cyan)+" "+Pad(l, inner)+" "+c.Paint("│", Cyan))
	}
	fmt.Fprintln(c.out, c.Paint("╰"+strings.Repeat("─", inner+2)+"╯", Cyan))
}
