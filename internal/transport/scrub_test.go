package transport

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// drive feeds the deltas to the scrubber and returns all the text it lets through, the flushed tail with it
func drive(s *Scrubber, deltas ...string) string {
	var out strings.Builder
	for _, delta := range deltas {
		out.WriteString(s.Feed(delta))
	}
	out.WriteString(s.Flush())
	return out.String()
}

// A reasoning block never reaches the reply text, wherever the stream splits it: a closed pair anywhere, a block opened at a line start
// to its close or to the end of the stream, a stray closer, every tag name in any case. Prose that names a tag mid-line stays, the first
// word after a block stays, and a stream with no tags passes through unchanged
func TestTheScrubberHidesReasoningAcrossDeltas(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		deltas []string
		want   string
	}{
		{"a closed pair in one delta", []string{"<think>reasoning</think>Hello world"}, "Hello world"},
		{"a thinking pair", []string{"<thinking>x</thinking>Hello"}, "Hello"},
		{"a reasoning pair", []string{"<reasoning>x</reasoning>Hello"}, "Hello"},
		{"a thought pair", []string{"<thought>x</thought>Hello"}, "Hello"},
		{"a scratchpad pair", []string{"<REASONING_SCRATCHPAD>x</REASONING_SCRATCHPAD>Hello"}, "Hello"},
		{"a pair in another case", []string{"<THINK>x</Think>Hello"}, "Hello"},
		{"a block open to the end of the stream", []string{"<think>reasoning text with no close"}, ""},
		{"prose that names a tag mid-line", []string{"Use the <think> element for reasoning"}, "Use the <think> element for reasoning"},
		{"a stray closer", []string{"Hello</think>world"}, "Helloworld"},
		{"an opening tag split after its bracket", []string{"<", "think>reasoning</think>done"}, "done"},
		{"a pair split mid-line", []string{"word<", "think>prose</think>more"}, "wordmore"},
		{"a block over four deltas", []string{"<think>", "Let me check their config", "</think>", "done"}, "done"},
		{"a block left open over three deltas", []string{"<think>", "The user wants", " to know something"}, ""},
		{"a first word after a block", []string{"<think>", "User wants to know things", "</think>", "Let me check their config."},
			"Let me check their config."},
		{"a stream with no tags", []string{"Hello ", "world ", "how ", "are ", "you?"}, "Hello world how are you?"},
		{"a block after a line of prose", []string{"Intro line\n", "<think>hidden", " plan</think>", "Answer"}, "Intro line\nAnswer"},
		{"a tag split in a script of its own", []string{"<思", "考>让我想想", "……</思考>", "\n答案是 42"}, "\n答案是 42"},
		{"a namespaced tag split", []string{"<mm:th", "ink>secret plan", "</mm:think>", "Answer."}, "Answer."},
		{"a closer split over deltas", []string{"<think>secret</th", "ink>Shown"}, "Shown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := drive(NewScrubber(), c.deltas...); got != c.want {
				t.Errorf("let through %q, want %q", got, c.want)
			}
		})
	}
	var deltas []string
	for _, r := range "<think>x</think>Hello world" {
		deltas = append(deltas, string(r))
	}
	if got := drive(NewScrubber(), deltas...); got != "Hello world" {
		t.Errorf("a pair fed one character at a time let through %q", got)
	}
}

// The end of one stream leaves the scrubber ready for the next as at the start of a line: a block the next opens is hidden, and a tail held
// back as the start of a tag goes out with the flush
func TestTheScrubberStartsEachStreamAtALineStart(t *testing.T) {
	t.Parallel()
	s := NewScrubber()
	if got := s.Feed("word"); got != "word" {
		t.Fatalf("let through %q", got)
	}
	if got := s.Flush(); got != "" {
		t.Fatalf("flushed %q", got)
	}
	if got := drive(s, "<think>", "secret reasoning", "</think>", "Visible answer"); got != "Visible answer" {
		t.Errorf("the next stream let through %q", got)
	}
	s = NewScrubber()
	if got := s.Feed("word<"); got != "word" {
		t.Fatalf("let through %q", got)
	}
	if got := s.Flush(); got != "<" {
		t.Fatalf("flushed %q", got)
	}
	if got := drive(s, "<think>hidden</think>Hello"); got != "Hello" {
		t.Errorf("the next stream let through %q", got)
	}
	s = NewScrubber()
	s.Feed("<think>hanging")
	if got := s.Flush(); got != "" {
		t.Errorf("an unterminated block flushed %q", got)
	}
	if got := drive(s, "Hello world"); got != "Hello world" {
		t.Errorf("the next stream let through %q", got)
	}
	s = NewScrubber()
	s.Feed("<think>first")
	if s.Hidden() != "first" {
		t.Errorf("the reasoning taken out is %q", s.Hidden())
	}
}

// Reply text keeps none of a model's reasoning blocks nor the tool calls some models write as text: closed blocks, a block left open at
// a line start, stray tags, tool-call blocks with a namespace, and a call cut mid-stream, while prose that mentions the tags stays whole
func TestStrippedTextKeepsNoReasoningNorCallMarkup(t *testing.T) {
	t.Parallel()
	cut := "Both gates started.\nwait</arg_value>\n<arg_key>session_id</arg_key>\n<arg_value>abc</arg_value>\n" +
		"<arg_key>timeout</arg_key>\n<arg_value>59"
	cases := []struct {
		name, text, want string
	}{
		{"nothing", "", ""},
		{"a closed block", "<think>reasoning</think>Hello world", "Hello world"},
		{"a block in another case", "<THINKING>x</THINKING>Hello", "Hello"},
		{"a namespaced block, a stray closer and an open block", "a <mm:think>hidden</mm:think> b. Report.</mm:think>Fixed.\n" +
			"<mm:think>open", "a  b. Report.Fixed."},
		{"a tool call block", `<tool_call>{"name": "x"}</tool_call>result`, "result"},
		{"a namespaced call block", "Checking the queue.\n<atem:function_calls>\n<atem:invoke name=\"default.terminal\">\n" +
			"<atem:parameter name=\"command\">echo hi</atem:parameter>\n</atem:invoke>\n</atem:function_calls>", "Checking the queue."},
		{"a namespaced call cut short", "Waiting.\n<atem:function_calls>\n<atem:invoke name=\"default.terminal\">", "Waiting."},
		{"a named function block", "Running it.\n<function name=\"search\">{\"q\": \"x\"}</function>", "Running it."},
		{"a call cut to argument fragments", cut, "Both gates started."},
		{"argument fragments alone", strings.SplitN(cut, "\n", 2)[1], ""},
		{"prose after argument fragments", cut + "\nThird line must survive.", "Both gates started.\nThird line must survive."},
		{"a call left open", "Waiting.\n<tool_call>process_manage", "Waiting."},
		{"fragments after a tool name", "Done.\nprocess_manage<arg_key>action</arg_key><arg_value>wait</arg_value>", "Done."},
		{"fragments cut in a value", "Hi.\nterminal<arg_key>command</arg_key><arg_value>ls -la", "Hi."},
	}
	for _, c := range cases {
		if got := strings.TrimSpace(StripReasoning(c.text)); got != c.want {
			t.Errorf("%s: kept %q, want %q", c.name, got, c.want)
		}
	}
	chinese := StripReasoning("<反思>内部推理</反思>最终答案\n<推理>未闭合的推理")
	if strings.Contains(chinese, "内部推理") || strings.Contains(chinese, "未闭合") || !strings.Contains(chinese, "最终答案") {
		t.Errorf("tags of another script kept %q", chinese)
	}
	for _, tag := range []string{"arg_key", "arg_value", "/arg_key", "/arg_value"} {
		prose := "First line stays.\nThe <" + tag + "> holds the parameter name.\nThird line must survive."
		if got := StripReasoning(prose); got != prose {
			t.Errorf("prose that names <%s> became %q", tag, got)
		}
	}
	mixed := "Use <function> in JS. The arg_key field maps to arg_value.\n<tool_call>x<arg_key>a</arg_key><arg_value>1</arg_value></tool_call>\nDone."
	got := StripReasoning(mixed)
	if !strings.Contains(got, "Use <function> in JS. The arg_key field maps to arg_value.") || !strings.HasSuffix(strings.TrimSpace(got), "Done.") ||
		strings.Contains(got, "<tool_call>") {
		t.Errorf("a call beside prose that names its tags became %q", got)
	}
	for text, opens := range map[string]bool{"<think>": true, "plan <THINKING kind=\"x\">": true, "<思考>": true, "no tags here": false,
		"</think>": false} {
		if OpensReasoning(text) != opens {
			t.Errorf("%q opens reasoning: %v", text, !opens)
		}
	}
}

// A wire of the test's own that streams the deltas given as reply text, then the reasoning of its own when told to, then ends with the
// error given and a reply whose text is every delta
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

// The reply text a caller is streamed and the reply it keeps hold none of a reasoning block the model wrote into its text, wherever the
// stream split it. What a block hid streams on as reasoning while the wire streams none of its own, and is kept as the reply's reasoning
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
		{"a block split everywhere", &deltas{text: split}, "Here is the answer.done", "The user wants the secret plan",
			"The user wants the secret plan"},
		{"a block when the wire streams reasoning of its own", &deltas{text: split, native: "native thought"}, "Here is the answer.done",
			"native thought", "The user wants the secret plan"},
		{"a block left open", &deltas{text: []string{"Answer first.\n", "<think>and then", " a plan never closed"}}, "Answer first.\n",
			"and then a plan never closed", "and then a plan never closed"},
		{"a held tail at the end of the reply", &deltas{text: []string{"Compare a <", "b"}}, "Compare a <b", "", ""},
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
				t.Errorf("the reply keeps %q", text)
			}
			if got := response.Message.GetReasoning(); got != c.kept {
				t.Errorf("the reply's reasoning is %q, want %q", got, c.kept)
			}
		})
	}
}

// A stream that broke before any visible text went on keeps what it held back, as the request is asked again; one that broke after keeps
// nothing back, and a caller that refused an event is told nothing more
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
		t.Errorf("a stream that broke before visible text streamed %q, %v", shown, err)
	}
	if shown, err := collect(&deltas{text: []string{"Partial answer <"}, err: broken}); shown != "Partial answer <" || !errors.Is(err, broken) {
		t.Errorf("a stream that broke after visible text streamed %q, %v", shown, err)
	}
	refusing := errors.New("no more")
	calls := 0
	_, err := (&scrubbed{client: &deltas{text: []string{"Hello <", "b"}}}).Stream(context.Background(), &provider.Request{},
		func(event provider.StreamEvent) error {
			calls++
			return refusing
		})
	if !errors.Is(err, refusing) || calls != 1 {
		t.Errorf("a refusing caller was told %d events, %v", calls, err)
	}
}
