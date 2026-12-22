package icebath

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
)

// TestServeMCPRelaysAStdioSession verifies that ServeMCP carries an MCP client's lines to an MCP session on the server and its answers
// back as lines, and returns nil once the input ended and every request was answered.
func TestServeMCPRelaysAStdioSession(t *testing.T) {
	srv := serving(t, ServerOptions{Dir: isolated(t), Private: true})
	c := clientOf(t, srv)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\r\n")
	var out bytes.Buffer
	if err := c.ServeMCP(timed(t), in, &out, MCPOptions{}); err != nil {
		t.Fatal(err)
	}
	said := out.String()
	if strings.Count(said, "\n") != 2 || !strings.Contains(said, `"protocolVersion":"2025-06-18"`) || !strings.Contains(said, `"events_poll"`) {
		t.Errorf("ServeMCP wrote %q, want the answers to initialize and tools/list, one per line", said)
	}
}

// TestServeMCPEndsWithItsContext verifies that a session whose MCP client still speaks ends when the program's context ends, after the
// answers that came so far, and that the reading of the client's lines stops once its input closes.
func TestServeMCPEndsWithItsContext(t *testing.T) {
	srv := serving(t, ServerOptions{Dir: isolated(t), Private: true})
	c := clientOf(t, srv)
	// The client's input never ends on its own, as an MCP host's does while it runs, and closes when the test ends.
	inRead, inWrite := io.Pipe()
	defer inWrite.Close()
	out := lineSink(make(chan string, 16))
	ctx, cancel := context.WithCancel(timed(t))
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- c.ServeMCP(ctx, inRead, out, MCPOptions{}) }()
	if _, err := io.WriteString(inWrite, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-out:
		if !strings.HasSuffix(answer, "\n") || !strings.Contains(answer, `"protocolVersion":"2025-06-18"`) {
			t.Fatalf("the answer to initialize is %q, want the session's protocol version on one line", answer)
		}
	case <-timed(t).Done():
		t.Fatal("the session never answered initialize")
	}
	cancel()
	select {
	case err := <-served:
		if connect.CodeOf(err) != connect.CodeCanceled && !errors.Is(err, context.Canceled) {
			t.Errorf("ServeMCP() after its context ended = %v, want the end of the context", err)
		}
	case <-timed(t).Done():
		t.Fatal("ServeMCP did not return once its context ended")
	}
}

// lineSink is an output that keeps each write as one line for the test to read, and drops what the test no longer reads.
type lineSink chan string

func (l lineSink) Write(p []byte) (int, error) {
	select {
	case l <- string(p):
	default:
	}
	return len(p), nil
}
