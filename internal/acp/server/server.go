package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/acp"
	acpconfig "github.com/nickheyer/icebath/v2/internal/acp/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	protocol "github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Longest one message to an editor may take to write, past which the editor is taken for gone
const writeWait = 30 * time.Second

type service struct {
	editors *acp.ACP
	// Ends with the server, which ends every editor served
	ctx  context.Context
	stop context.CancelFunc

	mu sync.Mutex
	// Editors being served, which Close waits for
	served sync.WaitGroup
}

func Register(host *server.Server, editors *acp.ACP) {
	s := &service{editors: editors}
	s.ctx, s.stop = context.WithCancel(context.Background())
	host.Register(s)
}

// Editors reach the agent over a socket of their own, so it mounts no service
func (s *service) Mount(*connect.Server) {}

// Ends the editors being served and waits until each has left
func (s *service) Close() error {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	s.served.Wait()
	return nil
}

// A WebSocket as the stream of lines the protocol travels in: each message of the socket is a line
type socket struct {
	conn *websocket.Conn
	// What is left to read of the message read last
	rest    []byte
	writing sync.Mutex
}

func (s *socket) Read(into []byte) (int, error) {
	for len(s.rest) == 0 {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			// An editor that left ends the stream as a stream ends
			if _, closed := errors.AsType[*websocket.CloseError](err); closed || errors.Is(err, net.ErrClosed) {
				return 0, io.EOF
			}
			return 0, err
		}
		if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
			continue
		}
		if data = bytes.TrimSpace(data); len(data) == 0 {
			continue
		}
		// A message of the socket that is one message of the protocol is put on one line, however it was laid out; one that holds several
		// lines, each a message of its own, is several messages
		var line bytes.Buffer
		if json.Valid(data) && json.Compact(&line, data) == nil {
			data = line.Bytes()
		}
		s.rest = append(data, '\n')
	}
	n := copy(into, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func (s *socket) Write(line []byte) (int, error) {
	s.writing.Lock()
	defer s.writing.Unlock()
	s.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := s.conn.WriteMessage(websocket.TextMessage, bytes.TrimRight(line, "\n")); err != nil {
		// An editor that takes nothing more is gone, which ends what reads it
		s.conn.Close()
		return 0, err
	}
	return len(line), nil
}

// Whether the request comes from a page of a website, which no editor is: a page of this computer aside, such as a tool a person
// runs there
func foreign(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	from, err := url.Parse(origin)
	return err != nil || !httpx.Loopback(from.Hostname())
}

// Serves one editor over the socket of its request for the profile whose key the request carried, until the editor leaves or the
// server closes
func (s *service) serve(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, why string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": why}})
	}
	cfg := server.Routed(r.Context())
	switch {
	case !cfg.GetBool(acpconfig.Enabled):
		refuse(http.StatusNotFound, "The profile "+cfg.Profile()+" answers no editors. Turn on Answer editors in /settings editors.")
		return
	case foreign(r):
		refuse(http.StatusForbidden, "Pages of websites do not reach the agent here.")
		return
	case !websocket.IsWebSocketUpgrade(r):
		refuse(http.StatusUpgradeRequired, "The agent speaks the Agent Client Protocol here over a WebSocket, one message of the protocol "+
			"to a message of the socket.")
		return
	}
	s.mu.Lock()
	closing := s.ctx.Err() != nil
	if !closing {
		s.served.Add(1)
	}
	s.mu.Unlock()
	if closing {
		refuse(http.StatusServiceUnavailable, "icebath is shutting down.")
		return
	}
	defer s.served.Done()
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return !foreign(r) }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(protocol.DefaultLineLimit)
	// A server that closes ends the socket, which ends what reads it
	left := context.AfterFunc(s.ctx, func() { conn.Close() })
	defer left()
	defer conn.Close()
	stream := &socket{conn: conn}
	// The editor is served past the request it came in with, until it leaves or icebath stops
	s.editors.Serve(s.ctx, cfg, stream, stream)
}

// Adds the address editors reach the agent at to the mux: /acp for the profile the server runs on, and under /p/<profile> for any
// other, each answering only with the key of its profile
func (s *service) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, prefix := range []string{"", "/p/{profile}"} {
		mux.Handle("GET "+prefix+"/acp", keyed(http.HandlerFunc(s.serve)))
	}
}
