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

// held is a test settings service returning written values by default and resolved values when Raw is true.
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

// TestLaunchesReadValuesInUse verifies that signal grace and passthrough env vars use evaluated settings.
func TestLaunchesReadValuesInUse(t *testing.T) {
	settings := held{
		written: map[string]string{launchconfig.SignalGrace: `"${GRACE}"`, terminalconfig.ClientEnvPassthrough: `["${PASS}"]`},
		used:    map[string]string{launchconfig.SignalGrace: "3", terminalconfig.ClientEnvPassthrough: `["AWS_PROFILE","KUBECONFIG"]`},
	}
	if grace := graceOf(t.Context(), settings, "work"); grace != 3*time.Second {
		t.Fatalf("graceOf() = %v, want 3s", grace)
	}
	if names := passthrough(t.Context(), settings, "work"); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("passthrough() = %v, want [AWS_PROFILE KUBECONFIG]", names)
	}
	// Verify a space-delimited variable expands into a slice.
	settings.used[terminalconfig.ClientEnvPassthrough] = `"AWS_PROFILE KUBECONFIG"`
	if names := passthrough(t.Context(), settings, "work"); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("passthrough() = %v, want [AWS_PROFILE KUBECONFIG]", names)
	}
	if grace := graceOf(t.Context(), held{}, "work"); grace != 0 {
		t.Fatalf("graceOf() with missing setting = %v, want 0", grace)
	}
}

// hostile embeds ANSI escapes, carriage returns, bells, bidi overrides, and TAG characters.
const hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\x07\U0000202E\U000E0041"

// risky reports whether text contains terminal escapes, unsafe controls, bidi overrides, or TAG characters.
func risky(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool {
		return r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
			r >= 0xe0000 && r <= 0xe007f
	})
}

// printingRun creates a test runner capturing stdout and stderr buffers.
func printingRun(o options, terminal bool) (*runner, *bytes.Buffer, *bytes.Buffer) {
	var out, errs bytes.Buffer
	return &runner{o: o, id: "abc", out: &out, errs: &errs, print: &printer{out: &out, errs: &errs, width: unsizedWidth,
		markup: agentconfig.MarkupRaw, layout: agentconfig.LayoutModern, terminal: terminal}}, &out, &errs
}

// TestRunPrintsModelTextSafely verifies that terminal output strips unsafe escapes and controls across all run messages.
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
	for name, printed := range map[string]string{"stdout": out.String(), "stderr": errs.String()} {
		if risky(printed) {
			t.Errorf("%s contains unsafe characters: %q", name, printed)
		}
	}
	for _, want := range []string{"Message: Plan the\nrelease\n", "Plan the\nrelease", "31m the\nrelease", " one\ntwo"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout = %q, missing %q", out.String(), want)
		}
	}
	for _, want := range []string{"Plan the release {\"path\": \"Plan the release\"}", "  ┊ Plan the release → Plan the\nrelease",
		"Plan the\nrelease\n", "Thinking: “Plan the release”", "Tool: Plan the release  “Plan the release”",
		"The subagent working on “Plan the release” failed: Plan the release.", "The subagent working on “Plan the release” stopped"} {
		if !strings.Contains(errs.String(), want) {
			t.Errorf("stderr = %q, missing %q", errs.String(), want)
		}
	}
}

// TestRunPrintsTheReplyAsWrittenIntoAPipe verifies that piped stdout preserves raw reply text while stderr stays sanitized.
func TestRunPrintsTheReplyAsWrittenIntoAPipe(t *testing.T) {
	r, out, errs := printingRun(options{}, false)
	r.echo(hostile)
	r.delta(hostile)
	r.message(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: hostile, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: hostile}}})
	if got := r.onScreen(hostile); got != hostile {
		t.Errorf("onScreen() = %q, want %q", got, hostile)
	}
	if strings.Count(out.String(), hostile) != 2 {
		t.Errorf("stdout = %q, want raw prompt and reply", out.String())
	}
	if risky(errs.String()) {
		t.Errorf("stderr contains unsafe characters: %q", errs.String())
	}
}

// unresolved is a stub session service returning not-found errors.
type unresolved struct {
	sessionsv1connect.SessionServiceClient
}

func (unresolved) Resolve(context.Context, *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	return nil, errors.New("session not found")
}

// chained is a stub session service returning sessions from a continuation map.
type chained struct {
	sessionsv1connect.SessionServiceClient
	by map[string]*sessionsv1.Session
}

func (c chained) Resolve(_ context.Context, request *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	if session, ok := c.by[request.GetRef()]; ok {
		return &sessionsv1.ResolveResponse{Session: session}, nil
	}
	return nil, errors.New("session not found")
}

// TestRunUsageSumsTheSessionsACompressionContinuedItIn verifies usage aggregation across compression continuation chains.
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
		t.Fatalf("segments() = %v, want [s3 s2 s1]", chain)
	}
	own, byTask, aux := r.usage(chain)
	if own.GetInput() != 85 || own.GetOutput() != 9 || own.GetApiCalls() != 4 {
		t.Errorf("own usage = %v, want 85 input, 9 output, 4 calls", own)
	}
	if title := byTask["title"]; title.GetInput() != 8 || title.GetApiCalls() != 2 {
		t.Errorf("title usage = %v, want 8 input, 2 calls", title)
	}
	if compression := byTask["compression"]; compression.GetInput() != 7 || compression.GetApiCalls() != 1 {
		t.Errorf("compression usage = %v, want 7 input, 1 call", compression)
	}
	if aux.GetInput() != 15 || aux.GetApiCalls() != 3 {
		t.Errorf("aux usage = %v, want 15 input, 3 calls", aux)
	}
	// Single-segment usage subtracts pre-run counters.
	if own := r.whole(r.segments(t.Context(), began)); own.GetInput() != 40 || own.GetOutput() != 4 || own.GetApiCalls() != 2 {
		t.Errorf("single-segment usage = %v, want 40 input, 4 output, 2 calls", own)
	}
	// Broken chains fall back to only the final segment.
	broken := &runner{sessions: chained{by: map[string]*sessionsv1.Session{"s3": last}}, spentOn: "s1", spent: r.spent, helped: r.helped}
	chain = broken.segments(t.Context(), last)
	if len(chain) != 1 || chain[0] != last {
		t.Fatalf("broken segments() = %v, want [s3]", chain)
	}
	if own := broken.whole(chain); own.GetInput() != 5 || own.GetOutput() != 1 || own.GetApiCalls() != 1 {
		t.Errorf("broken usage = %v, want 5 input, 1 output, 1 call", own)
	}
	// Nil session reports zero usage.
	if own := broken.whole(broken.segments(t.Context(), nil)); own.GetInput() != 0 || own.GetApiCalls() != 0 {
		t.Errorf("nil-session usage = %v, want zero", own)
	}
}

// TestRunEndsWithSafeText verifies that finish and exit.with sanitize reply, failure, and session ID text.
func TestRunEndsWithSafeText(t *testing.T) {
	r, out, errs := printingRun(options{quiet: true}, true)
	r.sessions, r.reply, r.failure, r.id = unresolved{}, hostile, hostile, "abc"+hostile
	var ended exit
	if err := r.finish(t.Context()); !errors.As(err, &ended) || ended.ExitCode() != exitEmpty {
		t.Fatalf("finish() = %v, want exitEmpty", err)
	}
	if risky(out.String()) || !strings.Contains(out.String(), "Plan the\nrelease") {
		t.Errorf("final reply stdout = %q", out.String())
	}
	if risky(errs.String()) || !strings.Contains(errs.String(), "✗ Plan the\nrelease") || !strings.Contains(errs.String(), "Session: abcPlan the release") {
		t.Errorf("finish() stderr = %q", errs.String())
	}
	var said bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&said)
	if err := (exit{code: exitFailed}).with(cmd, "✗ Model run failed: "+hostile); err == nil || risky(said.String()) ||
		said.String() != "✗ Model run failed: Plan the\nrelease\n" {
		t.Errorf("exit.with() = (%v, %q)", err, said.String())
	}
}

// listing is a stub tool service returning a tool and toolset with hostile characters.
type listing struct {
	toolsv1connect.UnimplementedToolServiceHandler
}

func (listing) List(context.Context, *toolsv1.ListRequest) (*toolsv1.ListResponse, error) {
	return &toolsv1.ListResponse{Tools: []*toolsv1.Tool{{Name: hostile, Toolset: hostile, Available: true}}}, nil
}

// TestToolListPrintsSafely verifies that list sanitizes tool and toolset names onto single lines.
func TestToolListPrintsSafely(t *testing.T) {
	services := connect.NewServer()
	toolsv1connect.RegisterToolServiceHandler(services, listing{})
	conn := connect.NewClient(connectinprocess.New(services))
	for sets, want := range map[bool]string{false: "Plan the release\tPlan the release\n", true: "Plan the release\t1 tool\n"} {
		var out bytes.Buffer
		if err := list(t.Context(), conn, &out, sets); err != nil || out.String() != want {
			t.Errorf("list(sets=%v) = (%q, %v), want %q", sets, out.String(), err, want)
		}
	}
}
