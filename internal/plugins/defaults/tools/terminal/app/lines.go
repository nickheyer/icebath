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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Most characters of a running line's output a window holds, its end
const held = 64 << 10

// apart is the run of blanks between a title and its details on one row, the gap between two cells in a row.
var apart = strings.Repeat(" ", render.ColumnGap)

// Runs the lines a user types in a window after a !, in their own shell in the session's folder
type lines struct{}

func (lines) Views() []toolsapp.View { return nil }

func (lines) Lines(conn *connect.Client) []toolsapp.Liner {
	service := linesv1connect.NewLineServiceClient(conn)
	// The user's usual shell, which the hint of every window names, is looked for on the disk once, here as the app starts rather than
	// on the UI loop as the first window opens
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

// Starts the line on the server, telling what it printed as it comes and how it ended. The stop it answers ends the call, which stops it
func start(ctx context.Context, service linesv1connect.LineServiceClient, run toolsapp.Run, told func(toolsapp.Ran)) func() {
	ctx, stop := context.WithCancel(ctx)
	go func() {
		defer stop()
		line := &printing{ran: toolsapp.Ran{Line: run.Line}, told: told}
		stream, err := service.Run(ctx, &linesv1.RunRequest{SessionId: run.Session, Profile: run.Profile, Line: run.Line, Folder: run.Folder,
			Shell: run.Shell})
		if err != nil {
			line.end(func(ran *toolsapp.Ran) { ran.Error = "The line was not run. " + strs.Full(tui.Reason(err)) })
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
				line.end(func(ran *toolsapp.Ran) { ran.Error = "The line stopped before it ended. " + strs.Full(tui.Reason(err)) })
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

// A line running as its stream prints it: what it printed so far, of which the last held characters are told, and the line as told last.
// A telling is made under the lock, so none overtakes the one after it and none is made once the line ended
type printing struct {
	mu      sync.Mutex
	ran     toolsapp.Ran
	printed []byte
	queued  bool
	told    func(toolsapp.Ran)
}

// Keeps what the line printed and tells it within a frame, its oldest let go of past twice what is told so the text never grows without end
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

// Tells what the line printed so far, its last held characters, unless the line ended and said so already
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

// Ends the line as the stream ended it, with what it printed so far and why it ended as set says, and tells it
func (p *printing) end(set func(ran *toolsapp.Ran)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ran.Output, p.ran.Done = p.output(), true
	set(&p.ran)
	p.told(p.ran)
}

// Ends the line as the server says it ended, and tells it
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
// scrolls with the transcript while it prints and after it ended, and its outcome when it did not end well or had no output. One plain line
// says when icebath kept only the end of what it printed. A tab in the output takes the columns up to its next stop, and a row the program drew
// over with carriage returns keeps only the text after the last one, matching a terminal's display.
func shown(ran toolsapp.Ran, width int, t theme.Theme, stop string) *toolsapp.Shown {
	head := render.Cool("! ", t) + ran.Line
	// Where it ran, as a shell's prompt says it, once the server said where
	if ran.Folder != "" {
		head += render.Dim(apart+"in "+fsx.Tilde(ran.Folder), t)
	}
	var rows []string
	limit := max(width, 1)
	for _, line := range strings.Split(strings.TrimRight(ansi.Strip(ran.Output), "\n"), "\n") {
		if ran.Output == "" {
			break
		}
		line = strings.TrimRight(line, "\r")
		if at := strings.LastIndex(line, "\r"); at >= 0 {
			line = line[at+1:]
		}
		line = render.Untab(line)
		// A line of no more bytes than the width takes no more cells, so it is one row as it is: a window draws a running line on every frame
		// it prints in, and only the lines too long are wrapped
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
	switch {
	case ran.Error != "":
		rows = append(rows, render.Bad(ran.Error, t))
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
