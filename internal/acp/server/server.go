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

	"github.com/lotekrelay/icebath/v2/internal/acp"
	acpconfig "github.com/lotekrelay/icebath/v2/internal/acp/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	protocol "github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Timeout for writing a single message to an editor WebSocket.
const writeWait = 30 * time.Second

type service struct {
	editors *acp.ACP
	// Cancelled when the server shuts down, stopping all active editor connections.
	ctx  context.Context
	stop context.CancelFunc

	mu sync.Mutex
	// Tracks active editor connections waited on by Close.
	served sync.WaitGroup
}

func Register(host *server.Server, editors *acp.ACP) {
	s := &service{editors: editors}
	s.ctx, s.stop = context.WithCancel(context.Background())
	host.Register(s)
}

// Mount is a no-op because editors connect over their dedicated WebSocket route.
func (s *service) Mount(*connect.Server) {}

// Close cancels active editor connections and waits for them to exit.
func (s *service) Close() error {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	s.served.Wait()
	return nil
}

// socket adapts a WebSocket connection to a newline-delimited JSON-RPC stream.
type socket struct {
	conn *websocket.Conn
	// Unread bytes from the most recently received WebSocket frame.
	rest    []byte
	writing sync.Mutex
}

func (s *socket) Read(into []byte) (int, error) {
	for len(s.rest) == 0 {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			// Treat WebSocket close errors as EOF on the underlying stream.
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
		// Compact single JSON messages onto one line; preserve multi-line batches as-is.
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
		// Close the socket on write failure so the reader unblocks and exits.
		s.conn.Close()
		return 0, err
	}
	return len(line), nil
}

// foreign reports whether the request originates from a non-loopback browser Origin.
func foreign(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	from, err := url.Parse(origin)
	return err != nil || !httpx.Loopback(from.Hostname())
}

// serve upgrades a WebSocket connection and serves ACP requests for the authenticated profile until disconnect or shutdown.
func (s *service) serve(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, why string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": why}})
	}
	cfg := server.Routed(r.Context())
	switch {
	case !cfg.GetBool(acpconfig.Enabled):
		refuse(http.StatusNotFound, "Profile "+cfg.Profile()+" does not accept editor connections. Enable ACP in /settings editors.")
		return
	case foreign(r):
		refuse(http.StatusForbidden, "Requests from external web origins are forbidden.")
		return
	case !websocket.IsWebSocketUpgrade(r):
		if r.ProtoMajor == 1 {
			// RFC 9110 wants a 426 to carry Upgrade with the protocol that the endpoint speaks, and wants a sender of Upgrade to list upgrade
			// in Connection so that proxies drop the field (sections 7.8 and 15.5.22). The HTTP server swaps a Connection field without close
			// for close when the request closes its connection, so the answer to such a request lists both. HTTP/2 carries neither field and
			// never upgrades a connection, so an HTTP/2 answer gives the protocol in its sentence.
			w.Header().Set("Upgrade", "websocket")
			connection := "Upgrade"
			if r.Close {
				connection = "Upgrade, close"
			}
			w.Header().Set("Connection", connection)
		}
		refuse(http.StatusUpgradeRequired, "This endpoint uses the Agent Client Protocol over WebSocket, one message per frame. Open "+
			"it as a WebSocket over HTTP/1.1.")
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
	// Close the WebSocket when the server shuts down so the read loop exits.
	left := context.AfterFunc(s.ctx, func() { conn.Close() })
	defer left()
	defer conn.Close()
	stream := &socket{conn: conn}
	// Serve with s.ctx so the connection outlives the HTTP upgrade request.
	s.editors.Serve(s.ctx, cfg, stream, stream)
}

// Routes registers the ACP WebSocket endpoint on the default and per-profile routes, protected by API key auth.
func (s *service) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, prefix := range []string{"", "/p/{profile}"} {
		mux.Handle("GET "+prefix+"/acp", keyed(http.HandlerFunc(s.serve)))
	}
	// Another method on /acp gets the HTTP API's 405, which the API gives on /p/<profile>/acp, without authentication. It never reaches
	// the Connect routes, which ask for the server password.
	mux.HandleFunc("/acp", unallowed)
}

// unallowed answers a request to /acp with a method other than GET, in the form of the HTTP API's 405: the Allow field and the JSON error
// with the code method_not_allowed.
func unallowed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", http.MethodGet)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusMethodNotAllowed)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": r.URL.Path + " requires GET, not " + r.Method + ".",
		"type": "invalid_request_error", "param": nil, "code": "method_not_allowed"}})
}
