package icebath

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

// MCPOptions say what the MCP session ServeMCP carries gets. A field left at its zero value follows the profile's settings.
type MCPOptions struct {
	// Profile is the profile the session works in, the window's profile when empty
	Profile string
	// Tools offers the agent's web, browser, image, skills and speech tools besides the chat app tools. Nil follows the profile's
	// tools.mcp.serve.tools setting
	Tools *bool
	// AcceptHooks runs the profile's hooks without asking during those tools' calls, which needs a client allowed to lower a
	// protection. Nil follows the tools.mcp.serve.accept_hooks setting
	AcceptHooks *bool
	// Directory is the folder on the server's computer the agent's tools work in. Empty takes the profile's folder for new sessions
	Directory string
}

// errMCPEnded is what ServeMCP returns when the server ended the MCP session while the MCP client still spoke.
var errMCPEnded = errors.New("The icebath server ended the MCP session while the MCP client was still using it. Start the MCP client " +
	"again to open a new session.")

// deadlined is a reader that may end a waiting read, such as a network connection or a pipe os.Pipe made. Standard input inherited
// as a pipe or a terminal refuses a deadline (os.ErrNoDeadline), since the runtime does not poll it.
type deadlined interface {
	SetReadDeadline(t time.Time) error
}

// ServeMCP makes this client an MCP server for a program that speaks MCP over a pair of streams, such as an MCP host that starts the
// program and talks to it over its standard input and output, the stdio transport of the MCP specification. Each line read from in is
// one message for an MCP session on the server the client reaches (McpService.Serve), and each message the session sends is written to
// out as one line. The tool list, the tool calls and their cancellation all run on the server, with no key and nothing that runs the
// icebath program, so a program in another language does the same by relaying lines to McpService.Serve.
//
// ServeMCP returns nil once in ended and the session answered everything it was sent. It returns the error of in when reading it
// failed, the error of out when writing it failed, and the stream's error when ctx ended or the server went away, as when a client made
// with Connect moves to another server (ErrMoved): an MCP session lives on one server, and the MCP client starts a new one. When it
// returns before in ended, it ends a read of in that still waits when in can end one (SetReadDeadline, which it leaves in the past),
// and otherwise the reading stops at the next line in delivers or when in closes.
func (c *Client) ServeMCP(ctx context.Context, in io.Reader, out io.Writer, opts MCPOptions) error {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := mcpv1connect.NewMcpServiceClient(c.conn).Serve(ctx)
	if err != nil {
		return err
	}
	s := &mcpStream{stream: stream}
	defer s.close()
	if err := s.send(&mcpv1.ServeRequest{Profile: opts.Profile, Tools: opts.Tools, AcceptHooks: opts.AcceptHooks,
		Directory: opts.Directory}); err != nil {
		return err
	}
	// relayed is closed once the reading of in ended, and failed is what ended it, nil when in ended and the session was told so.
	var failed error
	relayed := make(chan struct{})
	go func() {
		defer close(relayed)
		failed = s.relay(in, cancel)
	}()
	defer func() {
		cancel()
		select {
		case <-relayed:
		default:
			// A read that waits for the MCP client ends now when in takes the deadline, so the reading never outlives the session.
			// ServeMCP does not wait for a reader that refuses the deadline: its reading stops at the next line it delivers or when it
			// closes, and sends nothing, since the stream closes before ServeMCP returns.
			if waiting, ok := in.(deadlined); ok && waiting.SetReadDeadline(time.Now()) == nil {
				<-relayed
			}
		}
	}()
	for {
		response, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			if !s.told() {
				return errMCPEnded
			}
			// The session answered all the MCP client said, and the reading of in ends right after it told the session so.
			<-relayed
			return failed
		case err != nil:
			if parent.Err() == nil && ctx.Err() != nil {
				// The reading of in ended the session, and what ended it is the answer.
				<-relayed
				if failed != nil {
					return failed
				}
			}
			return err
		}
		if _, err := io.WriteString(out, response.GetMessage()+"\n"); err != nil {
			return err
		}
	}
}

// mcpStream is the stream of one MCP session, which the reading of in sends on while ServeMCP receives, and which no send reaches once
// it closed.
type mcpStream struct {
	stream mcpv1connect.McpServiceServeClientStream
	mu     sync.Mutex
	// said is set once the sending side closed because the MCP client's input ended, and closed once the stream was torn down
	said, closed bool
}

// send sends request, and refuses it once the stream closed.
func (s *mcpStream) send(request *mcpv1.ServeRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return net.ErrClosed
	}
	return s.stream.Send(request)
}

// done closes the sending side of the stream, which tells the session the MCP client said all it had to say.
func (s *mcpStream) done() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return net.ErrClosed
	}
	s.said = true
	return s.stream.CloseSend()
}

// told reports whether the session was told that the MCP client said all it had to say.
func (s *mcpStream) told() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.said
}

// close tears the stream down once. A send that runs ends first, which the end of the stream's context brings about.
func (s *mcpStream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.stream.Close()
	}
}

// relay sends every line of in to the session until in ends, then tells the session so. A line that cannot be sent and a read that
// fails end the session through cancel.
func (s *mcpStream) relay(in io.Reader, cancel context.CancelFunc) error {
	lines := bufio.NewReader(in)
	for {
		line, err := lines.ReadString('\n')
		if message := strings.TrimRight(line, "\r\n"); strings.TrimSpace(message) != "" {
			if sent := s.send(&mcpv1.ServeRequest{Message: message}); sent != nil {
				cancel()
				return sent
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			return s.done()
		case err != nil:
			cancel()
			return err
		}
	}
}
