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

// Maximum retained output bytes for a running line command
const held = 64 << 10

// Column separator spaces between a title and its details, as wide as the gap between table columns
func apart() string {
	return strings.Repeat(" ", render.ColumnGap)
}

// Strips terminal control sequences, bidi overrides, and TAG characters while preserving line breaks
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// Sanitizes text and collapses whitespace into a single line
func plain(text string) string {
	return strs.Line(drawable(text))
}

// Returns the last non-blank output line, or empty if none
func lastOutput(tail string) string {
	rows := toolsapp.Text(tail)
	if len(rows) == 0 {
		return ""
	}
	return strs.Line(rows[len(rows)-1])
}

// Handles '!' shell line execution in the UI
type lines struct{}

func (lines) Views() []toolsapp.View { return nil }

func (lines) Lines(conn *connect.Client) []toolsapp.Liner {
	service := linesv1connect.NewLineServiceClient(conn)
	// Preload the default shell off the UI thread for window input hints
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

// Streams a '!' command execution and returns a cancellation callback
func start(ctx context.Context, service linesv1connect.LineServiceClient, run toolsapp.Run, told func(toolsapp.Ran)) func() {
	ctx, stop := context.WithCancel(ctx)
	go func() {
		defer stop()
		line := &printing{ran: toolsapp.Ran{Line: run.Line}, told: told}
		stream, err := service.Run(ctx, &linesv1.RunRequest{SessionId: run.Session, Profile: run.Profile, Line: run.Line, Folder: run.Folder,
			Shell: run.Shell})
		if err != nil {
			line.end(func(ran *toolsapp.Ran) { ran.Error = "Could not run command. " + strs.Full(lang.Reason(err)) })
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
				// EOF before receiving RunEvent_Done means the connection dropped mid-command
				line.end(func(ran *toolsapp.Ran) {
					ran.Error = "Command stopped early because the connection to icebath closed."
				})
				return
			case err != nil && ctx.Err() != nil:
				line.end(func(ran *toolsapp.Ran) { ran.Stopped = true })
				return
			case err != nil:
				line.end(func(ran *toolsapp.Ran) {
					ran.Error = "Command stopped early. " + strs.Full(lang.Reason(err))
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

// Throttle streaming output updates to ~30fps
const tellEvery = time.Second / 30

// Thread-safe output buffer and completion reporter for a streaming command
type printing struct {
	mu      sync.Mutex
	ran     toolsapp.Ran
	printed []byte
	queued  bool
	told    func(toolsapp.Ran)
}

// Appends output, truncating older bytes past 2*held, and schedules a UI update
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

// Flushes buffered output unless the command has already finished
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

// Returns up to the trailing held bytes of captured output
func (p *printing) output() string {
	text := p.printed
	if len(text) > held {
		text = text[len(text)-held:]
	}
	return string(text)
}

// Marks the command finished on stream failure or cancellation and reports final state
func (p *printing) end(set func(ran *toolsapp.Ran)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ran.Output, p.ran.Done = p.output(), true
	set(&p.ran)
	p.told(p.ran)
}

// Applies the final server outcome and notifies the caller
func (p *printing) finish(ran toolsapp.Ran) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ran = ran
	p.ran.Done = true
	p.told(p.ran)
}

// Loads previously executed '!' commands for the session, oldest first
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

// Renders a '!' command header, sanitized wrapped output, and status footer
func shown(ran toolsapp.Ran, width int, t theme.Theme, stop string) *toolsapp.Shown {
	head := render.Cool("! ", t) + plain(ran.Line)
	// Show working directory when reported by the server
	if ran.Folder != "" {
		head += render.Dim(apart()+"in "+plain(fsx.Tilde(ran.Folder)), t)
	}
	var rows []string
	limit := max(width, 1)
	for _, line := range toolsapp.Text(ran.Output) {
		// Skip ANSI wrapping for lines that already fit within width
		if len(line) <= limit {
			rows = append(rows, line)
			continue
		}
		rows = append(rows, strings.Split(ansi.Hardwrap(line, limit, true), "\n")...)
	}
	printed := len(rows)
	if ran.Cut {
		rows = append([]string{render.Dim("Only the trailing output was kept.", t)}, rows...)
	}
	switch failure := plain(ran.Error); {
	case failure != "":
		rows = append(rows, render.Bad(failure, t))
	case !ran.Done:
		rows = append(rows, render.Dim("Running... "+stop+" stops it.", t))
	case ran.Stopped:
		rows = append(rows, render.Warm("Stopped by user.", t))
	case ran.Code != 0:
		rows = append(rows, render.Warm(fmt.Sprintf("Exited with code %d.", ran.Code), t))
	case len(rows) == 0:
		rows = append(rows, render.Dim("No output.", t))
	}
	return &toolsapp.Shown{Head: head, Folded: head + render.Dim(apart()+strs.Count(printed, "line"), t), Rows: rows, Open: true}
}
