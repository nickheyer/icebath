package cli

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/spf13/cobra"

	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
)

// Settings service that holds values as they are written, ${NAME} and all, and answers them raw as what they come to for use
type held struct {
	configv1connect.ConfigServiceClient
	written, used map[string]string
}

func (h held) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	values := h.written
	if request.GetRaw() {
		values = h.used
	}
	json, ok := values[request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// A launch waits out the signal grace and hands the session the variables of this shell as the settings are read for use
func TestLaunchesReadValuesInUse(t *testing.T) {
	settings := held{
		written: map[string]string{launchconfig.SignalGrace: `"${GRACE}"`, terminalconfig.ClientEnvPassthrough: `["${PASS}"]`},
		used:    map[string]string{launchconfig.SignalGrace: "3", terminalconfig.ClientEnvPassthrough: `["AWS_PROFILE","KUBECONFIG"]`},
	}
	if grace := graceOf(t.Context(), settings, "work"); grace != 3*time.Second {
		t.Fatalf("the grace is %v", grace)
	}
	if names := passthrough(t.Context(), settings, "work"); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("the names passed through are %v", names)
	}
	// A list written as one ${NAME} reads as the names its variable holds
	settings.used[terminalconfig.ClientEnvPassthrough] = `"AWS_PROFILE KUBECONFIG"`
	if names := passthrough(t.Context(), settings, "work"); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("the names passed through are %v", names)
	}
	if grace := graceOf(t.Context(), held{}, "work"); grace != 0 {
		t.Fatalf("with no setting the grace is %v", grace)
	}
}

// hostile is text from the model, a tool or the server with a color and a window title escape sequence, a carriage return, a bell, a
// bidi override and a hidden TAG character in it
const hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\x07\U0000202E\U000E0041"

// risky reports whether printed text has an escape sequence, a carriage return, another control character than a tab or a line break, a
// bidi control or a TAG character
func risky(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool {
		return r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
			r >= 0xe0000 && r <= 0xe007f
	})
}

// printingRun returns a run that prints its replies raw to out and its tool lines and notices to errs, as on a terminal when terminal is
// set and as into a pipe otherwise
func printingRun(o options, terminal bool) (*runner, *bytes.Buffer, *bytes.Buffer) {
	var out, errs bytes.Buffer
	return &runner{o: o, id: "abc", out: &out, errs: &errs, print: &printer{out: &out, errs: &errs, width: unsizedWidth,
		markup: agentconfig.MarkupRaw, layout: agentconfig.LayoutModern, terminal: terminal}}, &out, &errs
}

// Everything a run prints from the model, a tool or the server shows on a terminal without escape sequences, carriage returns, bells,
// bidi controls or TAG characters: the message, a reply that streams in pieces, even with a sequence or a CR LF split between two pieces,
// a reply that comes whole, the tool calls and results, the notices, and each subagent's thinking, tool, preview, goal and failure
func TestRunPrintsModelTextSafely(t *testing.T) {
	r, out, errs := printingRun(options{verbose: true}, true)
	r.echo(hostile)
	r.message(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: hostile, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: hostile,
		Arguments: `{"path": "` + hostile + `"}`}}})
	r.delta(hostile[:6])
	r.delta(hostile[6:])
	r.delta(" one\r")
	r.delta("\ntwo")
	r.print.ended()
	r.message(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolName: hostile, ToolCallId: "c1", Text: hostile})
	r.notice(hostile)
	r.subagent(&agentv1.Subagent{Kind: "thinking", Text: hostile})
	r.subagent(&agentv1.Subagent{Kind: "tool", Tool: hostile, Preview: hostile})
	r.subagent(&agentv1.Subagent{Kind: "complete", Status: "failed", Goal: hostile, Summary: hostile})
	r.subagent(&agentv1.Subagent{Kind: "complete", Status: "timeout", Goal: hostile})
	for name, printed := range map[string]string{"standard output": out.String(), "stderr": errs.String()} {
		if risky(printed) {
			t.Errorf("the run printed %q on its %s", printed, name)
		}
	}
	for _, want := range []string{"Message: Plan the\nrelease\n", "Plan the\nrelease", "31m the\nrelease", " one\ntwo"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the run printed %q on its standard output, without %q", out.String(), want)
		}
	}
	for _, want := range []string{"Plan the release {\"path\": \"Plan the release\"}", "  ┊ Plan the release → Plan the\nrelease",
		"Plan the\nrelease\n", "Thinking: “Plan the release”", "Tool: Plan the release  “Plan the release”",
		"The subagent working on “Plan the release” failed: Plan the release.", "The subagent working on “Plan the release” stopped"} {
		if !strings.Contains(errs.String(), want) {
			t.Errorf("the run printed %q on stderr, without %q", errs.String(), want)
		}
	}
}

// A reply printed into a pipe is data for a script, so it comes out as the agent wrote it, while the tool lines on stderr stay safe
func TestRunPrintsTheReplyAsWrittenIntoAPipe(t *testing.T) {
	r, out, errs := printingRun(options{}, false)
	r.echo(hostile)
	r.delta(hostile)
	r.message(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: hostile, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: hostile}}})
	if got := r.onScreen(hostile); got != hostile {
		t.Errorf("a reply for a pipe comes out as %q", got)
	}
	if strings.Count(out.String(), hostile) != 2 {
		t.Errorf("the run printed %q into a pipe, want the message and the reply as written", out.String())
	}
	if risky(errs.String()) {
		t.Errorf("the run printed %q on stderr", errs.String())
	}
}

// unresolved is a session service that can't find the run's session
type unresolved struct {
	sessionsv1connect.SessionServiceClient
}

func (unresolved) Resolve(context.Context, *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	return nil, errors.New("there is no such session")
}

// chained is a session service that answers each session of a compression chain by its id, and can't find any other
type chained struct {
	sessionsv1connect.SessionServiceClient
	by map[string]*sessionsv1.Session
}

func (c chained) Resolve(_ context.Context, request *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	if session, ok := c.by[request.GetRef()]; ok {
		return &sessionsv1.ResolveResponse{Session: session}, nil
	}
	return nil, errors.New("there is no such session")
}

// The run's usage sums the sessions it went through when a compression continued it in a new session: the session it began on less its
// usage before the run, and each continuation in full, the main loop and each helper task alike. A chain that does not reach the session
// the run began on counts the last session alone, in full
func TestRunUsageSumsTheSessionsACompressionContinuedItIn(t *testing.T) {
	began := &sessionsv1.Session{Id: "s1", Usage: &sessionsv1.Usage{Input: 100, Output: 10, ApiCalls: 3},
		Helpers: map[string]*sessionsv1.Usage{"title": {Input: 20, ApiCalls: 2}}}
	middle := &sessionsv1.Session{Id: "s2", ParentId: "s1", Relation: "continuation", Usage: &sessionsv1.Usage{Input: 40, Output: 4, ApiCalls: 1},
		Helpers: map[string]*sessionsv1.Usage{"compression": {Input: 7, ApiCalls: 1}}}
	last := &sessionsv1.Session{Id: "s3", ParentId: "s2", Relation: "continuation", Usage: &sessionsv1.Usage{Input: 5, Output: 1, ApiCalls: 1},
		Helpers: map[string]*sessionsv1.Usage{"title": {Input: 3, ApiCalls: 1}}}
	r := &runner{sessions: chained{by: map[string]*sessionsv1.Session{"s1": began, "s2": middle, "s3": last}}, spentOn: "s1",
		spent: &sessionsv1.Usage{Input: 60, Output: 6, ApiCalls: 1}, helped: map[string]*sessionsv1.Usage{"title": {Input: 15, ApiCalls: 1}}}
	chain := r.segments(t.Context(), last)
	if len(chain) != 3 || chain[0] != last || chain[1] != middle || chain[2] != began {
		t.Fatalf("the run went through %v, want s3, s2 and s1", chain)
	}
	own, byTask, aux := r.usage(chain)
	if own.GetInput() != 85 || own.GetOutput() != 9 || own.GetApiCalls() != 4 {
		t.Errorf("the run's own usage is %v, want 85 input, 9 output and 4 calls", own)
	}
	if title := byTask["title"]; title.GetInput() != 8 || title.GetApiCalls() != 2 {
		t.Errorf("the titles took %v, want 8 input and 2 calls", title)
	}
	if compression := byTask["compression"]; compression.GetInput() != 7 || compression.GetApiCalls() != 1 {
		t.Errorf("the compressions took %v, want 7 input and 1 call", compression)
	}
	if aux.GetInput() != 15 || aux.GetApiCalls() != 3 {
		t.Errorf("the helpers together took %v, want 15 input and 3 calls", aux)
	}
	// A run that ended on the session it began on counts what that session took since the run began
	if own := r.whole(r.segments(t.Context(), began)); own.GetInput() != 40 || own.GetOutput() != 4 || own.GetApiCalls() != 2 {
		t.Errorf("a run without a compression took %v, want 40 input, 4 output and 2 calls", own)
	}
	// A session on the way that can't be read leaves the last session alone, counted in full
	broken := &runner{sessions: chained{by: map[string]*sessionsv1.Session{"s3": last}}, spentOn: "s1", spent: r.spent, helped: r.helped}
	chain = broken.segments(t.Context(), last)
	if len(chain) != 1 || chain[0] != last {
		t.Fatalf("a chain that breaks went through %v, want s3 alone", chain)
	}
	if own := broken.whole(chain); own.GetInput() != 5 || own.GetOutput() != 1 || own.GetApiCalls() != 1 {
		t.Errorf("a chain that breaks took %v, want 5 input, 1 output and 1 call", own)
	}
	// A run whose final read failed counts nothing
	if own := broken.whole(broken.segments(t.Context(), nil)); own.GetInput() != 0 || own.GetApiCalls() != 0 {
		t.Errorf("a run without its session took %v", own)
	}
}

// The end of a run prints why its turn failed, its final reply and its session safely, and a message that ends the run early does too
func TestRunEndsWithSafeText(t *testing.T) {
	r, out, errs := printingRun(options{quiet: true}, true)
	r.sessions, r.reply, r.failure, r.id = unresolved{}, hostile, hostile, "abc"+hostile
	var ended exit
	if err := r.finish(t.Context()); !errors.As(err, &ended) || ended.ExitCode() != exitEmpty {
		t.Fatalf("a run whose turn failed ended with %v", err)
	}
	if risky(out.String()) || !strings.Contains(out.String(), "Plan the\nrelease") {
		t.Errorf("the final reply printed as %q", out.String())
	}
	if risky(errs.String()) || !strings.Contains(errs.String(), "✗ Plan the\nrelease") || !strings.Contains(errs.String(), "Session: abcPlan the release") {
		t.Errorf("the end of the run printed %q on stderr", errs.String())
	}
	var said bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&said)
	if err := (exit{code: exitFailed}).with(cmd, "✗ The model run failed: "+hostile); err == nil || risky(said.String()) ||
		said.String() != "✗ The model run failed: Plan the\nrelease\n" {
		t.Errorf("the run ended early with %v and printed %q", err, said.String())
	}
}

// listing is a tool service with one tool that an MCP server named
type listing struct {
	toolsv1connect.UnimplementedToolServiceHandler
}

func (listing) List(context.Context, *toolsv1.ListRequest) (*toolsv1.ListResponse, error) {
	return &toolsv1.ListResponse{Tools: []*toolsv1.Tool{{Name: hostile, Toolset: hostile, Available: true}}}, nil
}

// The tool and toolset names the run lists print as one safe line each
func TestToolListPrintsSafely(t *testing.T) {
	services := connect.NewServer()
	toolsv1connect.RegisterToolServiceHandler(services, listing{})
	conn := connect.NewClient(connectinprocess.New(services))
	for sets, want := range map[bool]string{false: "Plan the release\tPlan the release\n", true: "Plan the release\t1 tool\n"} {
		var out bytes.Buffer
		if err := list(t.Context(), conn, &out, sets); err != nil || out.String() != want {
			t.Errorf("the list printed %q and %v, want %q", out.String(), err, want)
		}
	}
}
