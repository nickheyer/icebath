package transport

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// drive feeds all deltas through s and appends the flushed tail.
func drive(s *Scrubber, deltas ...string) string {
	var out strings.Builder
	for _, delta := range deltas {
		out.WriteString(s.Feed(delta))
	}
	out.WriteString(s.Flush())
	return out.String()
}

// Scrubber removes closed, open-at-line-start, split, and stray reasoning tags across deltas
// while keeping mid-line tag mentions and plain text intact.
func TestTheScrubberHidesReasoningAcrossDeltas(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		deltas []string
		want   string
	}{
		{"closed pair in one delta", []string{"<think>reasoning</think>Hello world"}, "Hello world"},
		{"thinking pair", []string{"<thinking>x</thinking>Hello"}, "Hello"},
		{"reasoning pair", []string{"<reasoning>x</reasoning>Hello"}, "Hello"},
		{"thought pair", []string{"<thought>x</thought>Hello"}, "Hello"},
		{"scratchpad pair", []string{"<REASONING_SCRATCHPAD>x</REASONING_SCRATCHPAD>Hello"}, "Hello"},
		{"mixed-case pair", []string{"<THINK>x</Think>Hello"}, "Hello"},
		{"unclosed block to stream end", []string{"<think>reasoning text with no close"}, ""},
		{"mid-line tag mention", []string{"Use the <think> element for reasoning"}, "Use the <think> element for reasoning"},
		{"stray closer", []string{"Hello</think>world"}, "Helloworld"},
		{"opening tag split after bracket", []string{"<", "think>reasoning</think>done"}, "done"},
		{"mid-line pair split across deltas", []string{"word<", "think>prose</think>more"}, "wordmore"},
		{"block split across four deltas", []string{"<think>", "Let me check their config", "</think>", "done"}, "done"},
		{"unclosed block across three deltas", []string{"<think>", "The user wants", " to know something"}, ""},
		{"prose starting immediately after block", []string{"<think>", "User wants to know things", "</think>", "Let me check their config."},
			"Let me check their config."},
		{"plain stream without tags", []string{"Hello ", "world ", "how ", "are ", "you?"}, "Hello world how are you?"},
		{"block after prose line", []string{"Intro line\n", "<think>hidden", " plan</think>", "Answer"}, "Intro line\nAnswer"},
		{"split CJK tag", []string{"<思", "考>让我想想", "...</思考>", "\n答案是 42"}, "\n答案是 42"},
		{"split namespaced tag", []string{"<mm:th", "ink>secret plan", "</mm:think>", "Answer."}, "Answer."},
		{"split closer across deltas", []string{"<think>secret</th", "ink>Shown"}, "Shown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := drive(NewScrubber(), c.deltas...); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	var deltas []string
	for _, r := range "<think>x</think>Hello world" {
		deltas = append(deltas, string(r))
	}
	if got := drive(NewScrubber(), deltas...); got != "Hello world" {
		t.Errorf("character-by-character output = %q, want %q", got, "Hello world")
	}
}

// Flush resets Scrubber state so the next stream starts at a line boundary and flushes buffered tag prefixes.
func TestTheScrubberStartsEachStreamAtALineStart(t *testing.T) {
	t.Parallel()
	s := NewScrubber()
	if got := s.Feed("word"); got != "word" {
		t.Fatalf("Feed = %q", got)
	}
	if got := s.Flush(); got != "" {
		t.Fatalf("Flush = %q", got)
	}
	if got := drive(s, "<think>", "secret reasoning", "</think>", "Visible answer"); got != "Visible answer" {
		t.Errorf("subsequent stream output = %q", got)
	}
	s = NewScrubber()
	if got := s.Feed("word<"); got != "word" {
		t.Fatalf("Feed = %q", got)
	}
	if got := s.Flush(); got != "<" {
		t.Fatalf("Flush = %q, want %q", got, "<")
	}
	if got := drive(s, "<think>hidden</think>Hello"); got != "Hello" {
		t.Errorf("subsequent stream output = %q", got)
	}
	s = NewScrubber()
	s.Feed("<think>hanging")
	if got := s.Flush(); got != "" {
		t.Errorf("unterminated block Flush = %q, want empty", got)
	}
	if got := drive(s, "Hello world"); got != "Hello world" {
		t.Errorf("subsequent stream output = %q", got)
	}
	s = NewScrubber()
	s.Feed("<think>first")
	if s.Hidden() != "first" {
		t.Errorf("Hidden = %q, want %q", s.Hidden(), "first")
	}
}

// StripReasoning removes inline reasoning tags and text-encoded tool call markup while keeping prose tag mentions intact.
func TestStrippedTextKeepsNoReasoningNorCallMarkup(t *testing.T) {
	t.Parallel()
	cut := "Both gates started.\nwait</arg_value>\n<arg_key>session_id</arg_key>\n<arg_value>abc</arg_value>\n" +
		"<arg_key>timeout</arg_key>\n<arg_value>59"
	cases := []struct {
		name, text, want string
	}{
		{"empty string", "", ""},
		{"closed block", "<think>reasoning</think>Hello world", "Hello world"},
		{"uppercase block", "<THINKING>x</THINKING>Hello", "Hello"},
		{"namespaced block, stray closer, and open block", "a <mm:think>hidden</mm:think> b. Report.</mm:think>Fixed.\n" +
			"<mm:think>open", "a  b. Report.Fixed."},
		{"tool_call block", `<tool_call>{"name": "x"}</tool_call>result`, "result"},
		{"namespaced function_calls block", "Checking the queue.\n<atem:function_calls>\n<atem:invoke name=\"default.terminal\">\n" +
			"<atem:parameter name=\"command\">echo hi</atem:parameter>\n</atem:invoke>\n</atem:function_calls>", "Checking the queue."},
		{"truncated namespaced call", "Waiting.\n<atem:function_calls>\n<atem:invoke name=\"default.terminal\">", "Waiting."},
		{"named function block", "Running it.\n<function name=\"search\">{\"q\": \"x\"}</function>", "Running it."},
		{"truncated argument fragments", cut, "Both gates started."},
		{"argument fragments only", strings.SplitN(cut, "\n", 2)[1], ""},
		{"prose after argument fragments", cut + "\nThird line must survive.", "Both gates started.\nThird line must survive."},
		{"unclosed tool_call", "Waiting.\n<tool_call>process_manage", "Waiting."},
		{"argument fragments after tool name", "Done.\nprocess_manage<arg_key>action</arg_key><arg_value>wait</arg_value>", "Done."},
		{"truncated argument value", "Hi.\nterminal<arg_key>command</arg_key><arg_value>ls -la", "Hi."},
	}
	for _, c := range cases {
		if got := strings.TrimSpace(StripReasoning(c.text)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	chinese := StripReasoning("<反思>内部推理</反思>最终答案\n<推理>未闭合的推理")
	if strings.Contains(chinese, "内部推理") || strings.Contains(chinese, "未闭合") || !strings.Contains(chinese, "最终答案") {
		t.Errorf("CJK tags output = %q", chinese)
	}
	for _, tag := range []string{"arg_key", "arg_value", "/arg_key", "/arg_value"} {
		prose := "First line stays.\nThe <" + tag + "> contains the parameter name.\nThird line must survive."
		if got := StripReasoning(prose); got != prose {
			t.Errorf("prose mentioning <%s> became %q", tag, got)
		}
	}
	mixed := "Use <function> in JS. The arg_key field maps to arg_value.\n<tool_call>x<arg_key>a</arg_key><arg_value>1</arg_value></tool_call>\nDone."
	got := StripReasoning(mixed)
	if !strings.Contains(got, "Use <function> in JS. The arg_key field maps to arg_value.") || !strings.HasSuffix(strings.TrimSpace(got), "Done.") ||
		strings.Contains(got, "<tool_call>") {
		t.Errorf("mixed prose and tool call became %q", got)
	}
	for text, opens := range map[string]bool{"<think>": true, "plan <THINKING kind=\"x\">": true, "<思考>": true, "no tags here": false,
		"</think>": false} {
		if OpensReasoning(text) != opens {
			t.Errorf("OpensReasoning(%q) = %v, want %v", text, !opens, opens)
		}
	}
}

// deltas is a test provider.Client streaming preset text deltas, optional native reasoning, and a final error.
type deltas struct {
	text   []string
	native string
	err    error
}

func (d *deltas) Route() provider.Route {
	return provider.Route{Provider: "acme", Model: "acme/fast-1"}
}

func (d *deltas) Stream(_ context.Context, _ *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	if d.native != "" && fn != nil {
		if err := fn(provider.StreamEvent{Kind: provider.EventReasoningDelta, Text: d.native}); err != nil {
			return nil, err
		}
	}
	for _, text := range d.text {
		if fn != nil {
			if err := fn(provider.StreamEvent{Kind: provider.EventTextDelta, Text: text}); err != nil {
				return nil, err
			}
		}
	}
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: strings.Join(d.text, "")}}, d.err
}

// scrubbed strips inline reasoning blocks from both streamed deltas and the final message,
// emitting extracted reasoning events when the wire emits no native reasoning.
func TestNoReasoningBlockReachesTheCaller(t *testing.T) {
	t.Parallel()
	split := []string{"\n<thi", "nk>The user wants ", "the secret plan</th", "ink>", "Here is", " the answer.", "<", "/think> done"}
	cases := []struct {
		name      string
		wire      *deltas
		shown     string
		reasoning string
		kept      string
	}{
		{"split block", &deltas{text: split}, "Here is the answer.done", "The user wants the secret plan",
			"The user wants the secret plan"},
		{"split block with native reasoning", &deltas{text: split, native: "native thought"}, "Here is the answer.done",
			"native thought", "The user wants the secret plan"},
		{"unclosed block", &deltas{text: []string{"Answer first.\n", "<think>and then", " a plan never closed"}}, "Answer first.\n",
			"and then a plan never closed", "and then a plan never closed"},
		{"buffered tail at stream end", &deltas{text: []string{"Compare a <", "b"}}, "Compare a <b", "", ""},
		{"no tags", &deltas{text: []string{"\n\nHello ", "world"}}, "Hello world", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var shown, reasoning strings.Builder
			response, err := (&scrubbed{client: c.wire}).Stream(context.Background(), &provider.Request{}, func(event provider.StreamEvent) error {
				switch event.Kind {
				case provider.EventTextDelta:
					shown.WriteString(event.Text)
				case provider.EventReasoningDelta:
					reasoning.WriteString(event.Text)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if shown.String() != c.shown || reasoning.String() != c.reasoning {
				t.Errorf("streamed %q and reasoning %q, want %q and %q", shown.String(), reasoning.String(), c.shown, c.reasoning)
			}
			if text := response.Message.GetText(); strings.Contains(text, "secret") || strings.Contains(text, "think>") ||
				text != strings.TrimLeft(c.shown, "\n") && text != c.shown {
				t.Errorf("unexpected response text %q", text)
			}
			if got := response.Message.GetReasoning(); got != c.kept {
				t.Errorf("response Reasoning = %q, want %q", got, c.kept)
			}
		})
	}
}

// Buffered prefixes flush on error only after visible text has been emitted, and callback errors stop further emission.
func TestABrokenStreamReleasesItsHeldTailOnlyAfterVisibleText(t *testing.T) {
	t.Parallel()
	broken := errors.New("stream broke")
	collect := func(wire *deltas) (string, error) {
		var shown strings.Builder
		_, err := (&scrubbed{client: wire}).Stream(context.Background(), &provider.Request{}, func(event provider.StreamEvent) error {
			if event.Kind == provider.EventTextDelta {
				shown.WriteString(event.Text)
			}
			return nil
		})
		return shown.String(), err
	}
	if shown, err := collect(&deltas{text: []string{"<"}, err: broken}); shown != "" || !errors.Is(err, broken) {
		t.Errorf("stream failing before visible text emitted %q, %v", shown, err)
	}
	if shown, err := collect(&deltas{text: []string{"Partial answer <"}, err: broken}); shown != "Partial answer <" || !errors.Is(err, broken) {
		t.Errorf("stream failing after visible text emitted %q, %v", shown, err)
	}
	refusing := errors.New("no more")
	calls := 0
	_, err := (&scrubbed{client: &deltas{text: []string{"Hello <", "b"}}}).Stream(context.Background(), &provider.Request{},
		func(event provider.StreamEvent) error {
			calls++
			return refusing
		})
	if !errors.Is(err, refusing) || calls != 1 {
		t.Errorf("callback error still received %d events, err=%v", calls, err)
	}
}
