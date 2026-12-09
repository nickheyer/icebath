package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile is stored text with a color and a window title escape sequence, a carriage return, a bidi override and a hidden TAG character
// in it. calm is the same words with the line break that the carriage return makes, which is what a screen draws in its place for stored
// text. overwritten is what a terminal shows for the same text when a program prints it: the carriage return takes the row back to its
// start, and the program writes over what was there.
const (
	hostile     = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm        = "Plan the\nrelease"
	overwritten = "release"
)

// colors matches the color sequences a theme draws with, which are no part of the drawn text
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely checks one kind of site, where draw returns what the screen draws for the text: the hostile text draws exactly as want does,
// the words stay, and no escape sequence, carriage return, bell, bidi control or TAG character reaches the drawn text.
func drawsSafely(t *testing.T, site, want string, words []string, draw func(text string) []string) {
	t.Helper()
	got, same := strings.Join(draw(hostile), "\n"), strings.Join(draw(want), "\n")
	if got != same {
		t.Errorf("%s draws the text as %q, want %q", site, got, same)
	}
	bare := colors.ReplaceAllString(got, "")
	for _, word := range words {
		if !strings.Contains(bare, word) {
			t.Errorf("%s lost the words %q: %q", site, word, bare)
		}
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s draws %q", site, bare)
	}
}

// listing is a process service that lists the processes it holds
type listing struct {
	terminalv1connect.UnimplementedProcessServiceHandler
	processes []*terminalv1.Process
}

func (l *listing) List(context.Context, *terminalv1.ListRequest) (*terminalv1.ListResponse, error) {
	return &terminalv1.ListResponse{Processes: l.processes}, nil
}

// TestTerminalDrawsTextSafely gives the terminal screens stored and remote text with an escape sequence, a carriage return, a bidi
// override and a TAG character in it, draws it, and checks that none of them reaches the drawn text: the head and outcome of a line run
// in a window and what it printed, the terminal and process tool calls with their outcomes and what the processes printed, the
// processes screen with its rows, details, questions and output page, the dock of background processes, and the summary printed on quit.
func TestTerminalDrawsTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Ctx: t.Context()}}
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	stored := []string{"Plan the", "release"}
	rows := func(s *toolsapp.Shown) []string {
		if s == nil {
			t.Fatal("a view shows nothing")
		}
		return append([]string{s.Head, s.Folded}, s.Rows...)
	}
	encoded := func(value any) string {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	drawsSafely(t, "the head and outcome of a line", calm, stored, func(text string) []string {
		return rows(shown(toolsapp.Ran{Line: text, Folder: "/work/" + text, Output: "done", Error: text, Done: true}, 200, look, "ctrl+c"))
	})
	drawsSafely(t, "what a line printed", overwritten, []string{overwritten}, func(text string) []string {
		return rows(shown(toolsapp.Ran{Line: "make", Output: text + "\n" + text, Cut: true, Done: true, Code: 2}, 200, look, "ctrl+c"))
	})
	drawsSafely(t, "the terminal and process tool calls", calm, stored, func(text string) []string {
		arguments := encoded(map[string]any{"command": text + "\n" + text, "workdir": "/work/" + text})
		command := toolsapp.Call{Arguments: arguments,
			Result: encoded(map[string]any{"output": "done", "exit_code": 3, "exit_code_meaning": text, "cwd": "/work/" + text})}
		failed := toolsapp.Call{Arguments: arguments, Result: encoded(map[string]any{"output": "done", "error": text})}
		blocked := toolsapp.Call{Arguments: arguments, Result: encoded(map[string]any{"error": "refused", "user_summary": text, "status": "blocked"})}
		process := toolsapp.Call{Arguments: encoded(map[string]any{"action": "poll", "session_id": text}),
			Result: encoded(map[string]any{"command": text, "status": text, "output": "done", "showing": text, "total_lines": 4})}
		unnamed := toolsapp.Call{Arguments: encoded(map[string]any{"action": text, "session_id": text}), Result: encoded(map[string]any{"status": "ok"})}
		listed := toolsapp.Call{Arguments: encoded(map[string]any{"action": "list"}), Result: encoded(map[string]any{"processes": []map[string]any{
			{"command": text, "status": "running"}, {"command": text, "status": "exited", "exit_code": 1}}})}
		lines := []string{commandLine(command), processLine(process), processLine(unnamed)}
		for _, call := range []toolsapp.Call{command, failed, blocked} {
			lines = append(lines, rows(commandResult(call, 200, look))...)
		}
		for _, call := range []toolsapp.Call{process, listed} {
			lines = append(lines, rows(processResult(call, 200, look))...)
		}
		return lines
	})
	drawsSafely(t, "what a process printed", overwritten, []string{overwritten}, func(text string) []string {
		call := toolsapp.Call{Arguments: encoded(map[string]any{"action": "log", "session_id": "proc_1"}),
			Result: encoded(map[string]any{"command": "make", "status": "exited", "exit_code": 0, "output": text + "\n" + text})}
		ended := &terminalv1.Process{Id: "proc_1", Command: "make", Status: "exited", HasExitCode: true, SinceExitSeconds: 60,
			OutputTail: text + "\n" + text}
		running := &terminalv1.Process{Id: "proc_2", Command: "serve", Status: "running", UptimeSeconds: 5, OutputTail: text}
		r := &roster{kit: kit, rows: []*terminalv1.Process{ended}, read: now}
		lines := append(rows(processResult(call, 200, look)), r.detail(0)...)
		lines = append(lines, outputLines(ended, 200, look)...)
		head, items := listedAt([]*terminalv1.Process{running, ended}, now).Rows(200, now, look, false)
		return append(append(lines, head...), items...)
	})
	drawsSafely(t, "the processes screen and the dock", calm, stored, func(text string) []string {
		found := []*terminalv1.Process{
			{Id: text, Command: text, Cwd: "/work/" + text, Status: "exited", HasExitCode: true, ExitCode: 1, SinceExitSeconds: 60, OutputTail: "done"},
			{Id: text + "x", Status: "exited", CompletionReason: "killed", SinceExitSeconds: 30},
		}
		r := &roster{kit: kit, rows: found, read: now}
		var lines []string
		for i, p := range found {
			lines = append(append(append(lines, r.cells(p)...), r.detail(i)...), name(p))
			lines = append(lines, outputLines(p, 200, look)...)
		}
		head, items := listedAt(found, now).Rows(200, now, look, false)
		folded, _ := listedAt(found, now).Rows(200, now, look, true)
		return append(append(append(lines, head...), items...), folded...)
	})
	drawsSafely(t, "the summary printed on quit", calm, stored, func(text string) []string {
		services := connect.NewServer()
		terminalv1connect.RegisterProcessServiceHandler(services, &listing{processes: []*terminalv1.Process{
			{Id: "proc_1", Command: text, Status: "running"}, {Id: "proc_2", Status: "running"}, {Id: "proc_3", Command: "make", Status: "exited"}}})
		l := &leftover{processes: terminalv1connect.NewProcessServiceClient(connect.NewClient(connectinprocess.New(services)))}
		return l.Parting(t.Context(), true)
	})
}
