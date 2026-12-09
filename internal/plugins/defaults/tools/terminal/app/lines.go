package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	linesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lines/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lines/v1/linesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Cap in bytes on the output a window keeps for a running line, counted back from the end
const held = 64 << 10

// apart is the run of blanks between a title and its details on one row, the gap between two cells in a row.
var apart = strings.Repeat(" ", render.ColumnGap)

// drawable returns text from a command, a process, a tool result or a stored session that is safe to draw with its line breaks kept.
// term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a line behind a
// carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal
// never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// lastOutput returns the last row a process printed that is not blank, on one line, as toolsapp.Text draws the rows of an output. It is
// empty while the process printed nothing.
func lastOutput(tail string) string {
	rows := toolsapp.Text(tail)
	if len(rows) == 0 {
		return ""
	}
	return strs.Line(rows[len(rows)-1])
}

// Runs the lines a user types in a window after a !, in their own shell in the session's folder
type lines struct{}

func (lines) Views() []toolsapp.View { return nil }

func (lines) Lines(conn *connect.Client) []toolsapp.Liner {
	service := linesv1connect.NewLineServiceClient(conn)
	// Every window hint mentions the user's usual shell, so it is looked up on disk once here while the app starts, rather than on the UI
	// loop when the first window opens
	go term.DefaultShell()
	return []toolsapp.Liner{{
		Mark: "!",
		Hint: func(env *cards.Env) string { return "! for " + filepath.Base(env.Shell().Path) + " commands" },
		Run: func(ctx context.Context, run toolsapp.Run, told func(toolsapp.Ran)) func() {
			return start(ctx, service, run, told)
		},
		Kept: func(ctx context.Context, session, profile string) ([]toolsapp.Ran, error) {
			return kept(ctx, service, session, profile)
		},
		Shown: shown,
	}}
}

// Starts the line on the server and reports its output while it arrives, then how it ended. The returned stop function ends the call,
// which stops the line
func start(ctx context.Context, service linesv1connect.LineServiceClient, run toolsapp.Run, told func(toolsapp.Ran)) func() {
	ctx, stop := context.WithCancel(ctx)
	go func() {
		defer stop()
		line := &printing{ran: toolsapp.Ran{Line: run.Line}, told: told}
		stream, err := service.Run(ctx, &linesv1.RunRequest{SessionId: run.Session, Profile: run.Profile, Line: run.Line, Folder: run.Folder,
			Shell: run.Shell})
		if err != nil {
			line.end(func(ran *toolsapp.Ran) { ran.Error = "The line was not run. " + strs.Full(lang.Reason(err)) })
			return
		}
		defer stream.Close()
		for {
			event, err := stream.Receive()
			switch {
			case errors.Is(err, io.EOF) && ctx.Err() != nil:
				line.end(func(ran *toolsapp.Ran) { ran.Stopped = true })
				return
			case errors.Is(err, io.EOF):
				// The server ends the stream with the line's end, so one that closes without it lost the line on the way
				line.end(func(ran *toolsapp.Ran) {
					ran.Error = "The line stopped before it ended. The connection to icebath closed first."
				})
				return
			case err != nil && ctx.Err() != nil:
				line.end(func(ran *toolsapp.Ran) { ran.Stopped = true })
				return
			case err != nil:
				line.end(func(ran *toolsapp.Ran) {
					ran.Error = "The line stopped before it ended. " + strs.Full(lang.Reason(err))
				})
				return
			}
			switch kind := event.GetKind().(type) {
			case *linesv1.RunEvent_Output:
				line.print(kind.Output)
			case *linesv1.RunEvent_Done:
				line.finish(ranOf(kind.Done))
				return
			}
		}
	}()
	return stop
}

// Most often a running line tells what it printed, so a line that prints fast makes its text at most once a frame rather than once for
// every piece it prints
const tellEvery = time.Second / 30

// A running line fed by its stream: everything it printed so far, of which the last held bytes are reported, and the line as last
// reported. Each report is made under the lock, so no report overtakes the next one and none is made once the line ended
type printing struct {
	mu      sync.Mutex
	ran     toolsapp.Ran
	printed []byte
	queued  bool
	told    func(toolsapp.Ran)
}

// Keeps what the line printed and reports it within a frame. Once the text passes twice the reported size, the oldest output is dropped,
// so it never grows without end
func (p *printing) print(text string) {
	p.mu.Lock()
	p.printed = append(p.printed, text...)
	if len(p.printed) > held {
		p.ran.Cut = true
		if len(p.printed) > 2*held {
			p.printed = append(p.printed[:0], p.printed[len(p.printed)-held:]...)
		}
	}
	queue := !p.queued
	p.queued = true
	p.mu.Unlock()
	if queue {
		time.AfterFunc(tellEvery, p.tell)
	}
}

// Reports the last held bytes the line printed so far, unless the line already ended and reported its end
func (p *printing) tell() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queued = false
	if p.ran.Done {
		return
	}
	p.ran.Output = p.output()
	p.told(p.ran)
}

// The last held characters of what the line printed
func (p *printing) output() string {
	text := p.printed
	if len(text) > held {
		text = text[len(text)-held:]
	}
	return string(text)
}

// Ends the line when its stream ended, keeping its output so far, records why it ended through set, and reports it
func (p *printing) end(set func(ran *toolsapp.Ran)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ran.Output, p.ran.Done = p.output(), true
	set(&p.ran)
	p.told(p.ran)
}

// Ends the line with the outcome the server sent, and reports it
func (p *printing) finish(ran toolsapp.Ran) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ran = ran
	p.ran.Done = true
	p.told(p.ran)
}

// The lines run in the session before, oldest first
func kept(ctx context.Context, service linesv1connect.LineServiceClient, session, profile string) ([]toolsapp.Ran, error) {
	response, err := service.List(ctx, &linesv1.ListRequest{SessionId: session, Profile: profile})
	if err != nil {
		return nil, err
	}
	var out []toolsapp.Ran
	for _, line := range response.GetLines() {
		ran := ranOf(line)
		ran.Done = true
		out = append(out, ran)
	}
	return out, nil
}

func ranOf(line *linesv1.Line) toolsapp.Ran {
	return toolsapp.Ran{Time: line.GetTime().AsTime(), Line: line.GetCommand(), Output: line.GetOutput(), Cut: line.GetCut(), Code: int(line.GetCode()),
		Stopped: line.GetStopped(), Error: line.GetError(), Folder: line.GetFolder()}
}

// shown returns a line's window view: the line under the shell's mark, then every output row wrapped to the window's row width, which
// scrolls with the transcript while it prints and after it ended, and its outcome when it did not end well or had no output. One plain
// line says when icebath kept only the end of what it printed. The output rows are those toolsapp.Text draws: a tab in the output takes the
// columns up to its next stop, a row the program drew over with carriage returns keeps only the text after the last one, matching a
// terminal's display, and no escape sequence or hidden character the program printed reaches the window. The line, its folder and its
// error come from the session's store and the server, so they are made safe to draw too.
func shown(ran toolsapp.Ran, width int, t theme.Theme, stop string) *toolsapp.Shown {
	head := render.Cool("! ", t) + plain(ran.Line)
	// The folder it ran in, shown the way a shell prompt shows it, once the server reported it
	if ran.Folder != "" {
		head += render.Dim(apart+"in "+plain(fsx.Tilde(ran.Folder)), t)
	}
	var rows []string
	limit := max(width, 1)
	for _, line := range toolsapp.Text(ran.Output) {
		// A line with no more bytes than the width takes no more cells, so it stays one row unchanged: a window draws a running line on every
		// frame it prints in, and only overlong lines are wrapped
		if len(line) <= limit {
			rows = append(rows, line)
			continue
		}
		rows = append(rows, strings.Split(ansi.Hardwrap(line, limit, true), "\n")...)
	}
	printed := len(rows)
	if ran.Cut {
		rows = append([]string{render.Dim("icebath kept only the end of the output.", t)}, rows...)
	}
	switch failure := plain(ran.Error); {
	case failure != "":
		rows = append(rows, render.Bad(failure, t))
	case !ran.Done:
		rows = append(rows, render.Dim("Running... "+stop+" stops it.", t))
	case ran.Stopped:
		rows = append(rows, render.Warm("You stopped it.", t))
	case ran.Code != 0:
		rows = append(rows, render.Warm(fmt.Sprintf("It ended with exit code %d.", ran.Code), t))
	case len(rows) == 0:
		rows = append(rows, render.Dim("It printed nothing.", t))
	}
	return &toolsapp.Shown{Head: head, Folded: head + render.Dim(apart+strs.Count(printed, "line"), t), Rows: rows, Open: true}
}
