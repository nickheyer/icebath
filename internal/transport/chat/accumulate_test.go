package chat

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

func TestAccumulatorCases(t *testing.T) {
	t.Parallel()

	t.Run("interleaved indexes", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "c0", Name: "read", Arguments: `{"path":"a`},
			{Index: 1, ID: "c1", Name: "write", Arguments: `{"path":"b`},
			{Index: 0, Arguments: `.txt"}`},
			{Index: 1, Arguments: `.txt"}`},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 2 || calls[0].Name != "read" || calls[0].Arguments != `{"path":"a.txt"}` ||
			calls[1].Name != "write" || calls[1].Arguments != `{"path":"b.txt"}` {
			t.Fatalf("unexpected interleaved calls: %+v", calls)
		}
	})

	t.Run("index-0 reuse followed by index 1", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "c1", Name: "read", Arguments: `{"a":1}`},
			{Index: 0, ID: "c2", Name: "write", Arguments: `{"b":2}`},
			{Index: 1, ID: "c3", Name: "grep", Arguments: `{"c":3}`},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 3 {
			t.Fatalf("Len() = %d, want 3 (%+v)", a.Len(), calls)
		}
		if calls[0].ID != "c1" || calls[0].Arguments != `{"a":1}` ||
			calls[1].ID != "c2" || calls[1].Arguments != `{"b":2}` ||
			calls[2].ID != "c3" || calls[2].Arguments != `{"c":3}` {
			t.Fatalf("calls merged or misordered: %+v", calls)
		}
	})

	t.Run("rotating per-chunk IDs", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "id-1", Name: "search", Arguments: ""},
			{Index: 0, ID: "id-2", Arguments: `{"q":"he`},
			{Index: 0, ID: "id-3", Arguments: `llo"}`},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 1 || calls[0].ID != "id-1" || calls[0].Name != "search" || calls[0].Arguments != `{"q":"hello"}` {
			t.Fatalf("rotating IDs split call: %+v", calls)
		}
	})

	t.Run("call with no arguments", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "c1", Name: "pwd", Arguments: ""},
			{Index: 0, ID: "c2", Name: "pwd", Arguments: ""},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 2 || calls[0].ID != "c1" || calls[0].Name != "pwd" || calls[0].Arguments != "" ||
			calls[1].ID != "c2" || calls[1].Name != "pwd" || calls[1].Arguments != "" {
			t.Fatalf("unexpected empty-arg calls: %+v", calls)
		}
	})

	t.Run("duplicate IDs", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "dup", Name: "read", Arguments: `{"a":1}`},
			{Index: 0, ID: "dup", Name: "read", Arguments: `{"b":2}`},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 2 || calls[0].Arguments != `{"a":1}` || calls[1].Arguments != `{"b":2}` {
			t.Fatalf("duplicate IDs merged: %+v", calls)
		}
	})

	t.Run("arguments split mid-UTF-8 and mid-escape", func(t *testing.T) {
		a := NewAccumulator()
		euro := "€" // 3 bytes: 0xE2 0x82 0xAC
		chunks := []string{
			`{"text":"a\`,
			`"b` + euro[:2],
			euro[2:] + `"}`,
		}
		for i, part := range chunks {
			td := ToolDelta{Index: 0, Arguments: part}
			if i == 0 {
				td.ID, td.Name = "c1", "echo"
			}
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		want := `{"text":"a\"b€"}`
		if a.Len() != 1 || calls[0].Arguments != want {
			t.Fatalf("got %q, want %q", calls[0].Arguments, want)
		}
		if !a.closed(0) {
			t.Fatal("expected slot 0 to be closed")
		}
	})

	t.Run("replace overwrites buffered arguments", func(t *testing.T) {
		a := NewAccumulator()
		if name, slot, err := a.Feed(ToolDelta{Index: 0, ID: "c1", Name: "edit", Arguments: `{"text":"hel"}`}); err != nil || name != "edit" || slot != 0 {
			t.Fatalf("first Feed = (%q, %d, %v)", name, slot, err)
		}
		if name, slot, err := a.Feed(ToolDelta{Index: 0, ID: "c1", Name: "edit", Arguments: `{"text":"hello"}`, Replace: true}); err != nil || name != "" || slot != 0 {
			t.Fatalf("replace Feed = (%q, %d, %v)", name, slot, err)
		}
		calls := a.Calls()
		if a.Len() != 1 || calls[0].Arguments != `{"text":"hello"}` {
			t.Fatalf("unexpected replaced call: %+v", calls)
		}
	})

	t.Run("trailing finish chunk repeating ID and name with empty args", func(t *testing.T) {
		a := NewAccumulator()
		for i, td := range []ToolDelta{
			{Index: 0, ID: "c1", Name: "read", Arguments: `{"path":"a.txt"}`},
			{Index: 0, ID: "c1", Name: "read", Arguments: ""},
			{Index: 0, ID: "", Name: "read", Arguments: "", Signature: "sig"},
		} {
			name, _, err := a.Feed(td)
			if err != nil {
				t.Fatal(err)
			}
			if i > 0 && name != "" {
				t.Fatalf("repeat %d announced the call again as %q", i, name)
			}
		}
		calls := a.Calls()
		if a.Len() != 1 || calls[0].ID != "c1" || calls[0].Name != "read" || calls[0].Arguments != `{"path":"a.txt"}` || calls[0].Signature != "sig" {
			t.Fatalf("trailing repeat created phantom call or lost metadata: %+v", calls)
		}
	})

	t.Run("trailing repeat without IDs", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, Name: "read", Arguments: `{"path":"a.txt"}`},
			{Index: 0, Name: "read", Arguments: " "},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 1 || calls[0].Name != "read" || calls[0].Arguments != `{"path":"a.txt"}` {
			t.Fatalf("trailing repeat without IDs created phantom call: %+v", calls)
		}
	})

	t.Run("duplicate IDs split header and body across chunks", func(t *testing.T) {
		a := NewAccumulator()
		var names []string
		for _, td := range []ToolDelta{
			{Index: 0, ID: "dup", Name: "read", Arguments: `{"a":1}`},
			{Index: 0, ID: "dup", Name: "read", Arguments: ""},
			{Index: 0, Arguments: `{"b":2}`},
		} {
			name, _, err := a.Feed(td)
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
		calls := a.Calls()
		if a.Len() != 2 || calls[0].ID != "dup" || calls[0].Name != "read" || calls[0].Arguments != `{"a":1}` ||
			calls[1].ID != "dup" || calls[1].Name != "read" || calls[1].Arguments != `{"b":2}` {
			t.Fatalf("duplicate ID split call corrupted: %+v", calls)
		}
		if names[0] != "read" || names[1] != "" || names[2] != "read" {
			t.Fatalf("announced names = %q, want each call announced once when its arguments arrive", names)
		}
	})

	t.Run("header without IDs keeps its own metadata for the call it heads", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, Name: "read", Arguments: `{"a":1}`, Signature: "first"},
			{Index: 0, Name: "read", Arguments: "", Signature: "second"},
			{Index: 0, Arguments: `{"b":2}`},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 2 || calls[0].Signature != "first" || calls[0].Arguments != `{"a":1}` || calls[1].ID != "" ||
			calls[1].Name != "read" || calls[1].Signature != "second" || calls[1].Arguments != `{"b":2}` {
			t.Fatalf("header metadata went to the wrong call or the header borrowed an ID: %+v", calls)
		}
	})

	t.Run("held repeat followed by another call", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "c1", Name: "read", Arguments: `{"a":1}`},
			{Index: 0, ID: "c1", Name: "read", Arguments: "", Signature: "sig"},
			{Index: 0, ID: "c2", Name: "write", Arguments: `{"b":2}`},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 2 || calls[0].ID != "c1" || calls[0].Signature != "sig" || calls[1].ID != "c2" || calls[1].Name != "write" ||
			calls[1].Arguments != `{"b":2}` || calls[1].Signature != "" {
			t.Fatalf("held repeat merged into the wrong call: %+v", calls)
		}
	})

	t.Run("held repeat followed by replaced arguments", func(t *testing.T) {
		a := NewAccumulator()
		for _, td := range []ToolDelta{
			{Index: 0, ID: "c1", Name: "edit", Arguments: `{"text":"hel"}`},
			{Index: 0, ID: "c1", Name: "edit", Arguments: ""},
			{Index: 0, ID: "c1", Name: "edit", Arguments: `{"text":"hello"}`, Replace: true},
		} {
			if _, _, err := a.Feed(td); err != nil {
				t.Fatal(err)
			}
		}
		calls := a.Calls()
		if a.Len() != 1 || calls[0].Arguments != `{"text":"hello"}` {
			t.Fatalf("replace after a held repeat = %+v, want one call with the replaced arguments", calls)
		}
	})
}

func TestStreamSkipsBareDataKeepaliveFrames(t *testing.T) {
	t.Parallel()
	b := &Builder{}
	p := &prepared{request: &provider.Request{Model: "model-a"}, call: &provider.Call{}}
	s := newStream(b, provider.Route{Provider: "vendor", Model: "model-a"}, p, nil, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}})

	sse := strings.Join([]string{
		`data: {"model":"model-a","choices":[{"index":0,"delta":{"content":"Hello "}}]}`,
		``,
		`data:`,
		``,
		`data:   `,
		``,
		`data: {"model":"model-a","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	events := transport.NewEvents(strings.NewReader(sse))
	for {
		f, err := events.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		_, stop, err := s.Frame(f)
		if err != nil {
			t.Fatalf("Frame(%+v) failed: %v", f, err)
		}
		if stop {
			break
		}
	}
	resp, err := s.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if resp.Message.GetText() != "Hello world" || resp.FinishReason != "stop" {
		t.Fatalf("resp = (%q, %q), want (Hello world, stop)", resp.Message.GetText(), resp.FinishReason)
	}

	// An event: error frame without data is a stream error with the generic code, never the empty frame code that switches a session to
	// non-streaming requests.
	_, _, err = s.Frame(&transport.Frame{Event: "error", HasData: true, Data: ""})
	streamErr, ok := errors.AsType[*transport.StreamError](err)
	if !ok {
		t.Fatalf("error event without data returned %v, want *transport.StreamError", err)
	}
	object, _ := streamErr.Body["error"].(map[string]any)
	if object["code"] == transport.CodeEmptyFrame || object["code"] != "provider_stream_error" ||
		object["message"] != "The provider sent a streaming error event without details." {
		t.Fatalf("error event without data returned body %+v, want the generic stream error code and the missing details named", object)
	}
}
