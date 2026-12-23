package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ControlProtocol is the version of the local control channel's line protocol.
const ControlProtocol = 1

// Control channel verbs.
const (
	// VerbIdentify answers who serves this settings folder and in which state.
	VerbIdentify = "identify"
	// VerbStatus answers the server's live health.
	VerbStatus = "status"
	// VerbTicket mints a single-use ticket for a verified same-user peer.
	VerbTicket = "ticket"
	// VerbYield asks the embedded server that hosts this settings folder to hand it over to the icebath server starting for it.
	VerbYield = "yield"
)

// Server states reported by the control channel.
const (
	StateStarting = "starting"
	StateReady    = "ready"
	StateDraining = "draining"
)

// Control channel limits.
const (
	controlRequestMost  = 64 << 10
	controlResponseMost = 512 << 10
	// controlIO bounds how long a peer may take to send its request or read the answer.
	controlIO = 2 * time.Second
	// controlWait is the default deadline for a client query.
	controlWait = 2 * time.Second
)

// Control channel errors a client branches on.
var (
	// ErrControlAbsent means no server listens on the settings folder's control channel.
	ErrControlAbsent = errors.New("No icebath server is serving this settings folder.")
	// ErrControlInaccessible means a server listens but this process may not talk to it.
	ErrControlInaccessible = errors.New("The icebath server for this settings folder belongs to another account, so this process cannot reach it.")
	// ErrControlConflict means another live server already owns the settings folder's control channel.
	ErrControlConflict = errors.New("Another icebath server is already serving this settings folder. Stop it before starting this one.")
)

// ControlRequest is one request line on the control channel.
type ControlRequest struct {
	Protocol int             `json:"protocol"`
	Verb     string          `json:"verb"`
	ID       json.RawMessage `json:"id,omitempty"`
	Params   json.RawMessage `json:"params,omitempty"`
}

// ControlResponse is one response line on the control channel.
type ControlResponse struct {
	OK       bool            `json:"ok"`
	Protocol int             `json:"protocol"`
	ID       json.RawMessage `json:"id,omitempty"`
	Error    string          `json:"error,omitempty"`
	Code     string          `json:"code,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
}

// Identity answers VerbIdentify.
type Identity struct {
	Protocol int    `json:"protocol"`
	Instance string `json:"instance"`
	PID      int    `json:"pid"`
	State    string `json:"state"`
	Version  string `json:"version"`
	Commit   string `json:"commit"`
	// Folder is the hash of the settings folder (Folder), so a client can tell a server of another folder.
	Folder     string    `json:"folder"`
	Address    string    `json:"address,omitempty"`
	Since      time.Time `json:"since,omitzero"`
	Supervisor string    `json:"supervisor,omitempty"`
	Profiles   []string  `json:"profiles"`
	// Embedded is set when a program that runs an icebath server in its own process hosts the folder (Server.Host) and hands it over to
	// an icebath server that starts for it. Its Address is then where that program listens for the other clients of this computer.
	Embedded bool `json:"embedded,omitempty"`
}

// Status answers VerbStatus.
type Status struct {
	Protocol int       `json:"protocol"`
	State    string    `json:"state"`
	Well     bool      `json:"well"`
	Address  string    `json:"address,omitempty"`
	Since    time.Time `json:"since,omitzero"`
	Problems []Problem `json:"problems,omitempty"`
	Answered time.Time `json:"answered"`
	PID      int       `json:"pid"`
	// Attaching is set while a minted ticket waits to be redeemed, or within TicketLife after a redemption while its client finishes
	// attaching.
	Attaching bool `json:"attaching"`
}

// TicketAsk is the parameter object of VerbTicket.
type TicketAsk struct {
	// Profile the ticket binds, and the instance the client identified, so a ticket is never minted by a server that replaced it.
	Profile  string `json:"profile"`
	Instance string `json:"instance"`
	Purpose  string `json:"purpose"`
	Scope    string `json:"scope,omitempty"`
	// Subject names the signed-in principal a verified peer, such as a web front end with its own sign-in, acts for. It must be a login
	// subject of the form auth:v1:["provider","issuer","user"]. Empty mints the ticket for the peer itself. The peer check stays the
	// trust boundary: a named subject only relabels who that same verified peer is.
	Subject string `json:"subject,omitempty"`
	// RestartWait, when present, must be refuse: the connection that redeems the ticket is then refused while the server is stopping.
	RestartWait *string `json:"restart_wait,omitempty"`
}

// TicketAnswer answers VerbTicket.
type TicketAnswer struct {
	Ticket   string `json:"ticket"`
	Expires  int    `json:"expires_in_seconds"`
	Instance string `json:"instance"`
	Profile  string `json:"profile"`
	// Protocol is the control protocol the ticket was minted under.
	Protocol int `json:"runtime_protocol"`
}

// LoginSubjectPrefix starts a login subject a verified peer may name in TicketAsk.Subject.
const LoginSubjectPrefix = "auth:v1:"

// loginSubject reports whether subject is a login subject: the prefix and a JSON array of exactly three strings naming the provider,
// issuer and user. A bare label could collide with a peer subject such as uid:1000, so it never qualifies.
func loginSubject(subject string) bool {
	rest, ok := strings.CutPrefix(subject, LoginSubjectPrefix)
	if !ok || len(subject) > ticketLongest {
		return false
	}
	var parts []json.RawMessage
	if json.Unmarshal([]byte(rest), &parts) != nil || len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		var text string
		if !bytes.HasPrefix(bytes.TrimSpace(part), []byte{'"'}) || json.Unmarshal(part, &text) != nil {
			return false
		}
	}
	return true
}

// controlState carries the server's lifecycle for the control channel.
type controlState struct {
	// Random ID of this server run, made the first time anything reads it
	made     sync.Once
	instance string
	state    atomic.Pointer[string]
}

// id returns the random ID of this server run, which the control channel reports and tickets bind. It is made the first time it is
// read, which a server does when it starts serving and an embedded server when it starts hosting, so a process that does neither makes
// none.
func (c *controlState) id() string {
	c.made.Do(func() { c.instance = strs.Random(32) })
	return c.instance
}

func (c *controlState) set(state string) {
	c.state.Store(&state)
}

// ready moves the state to ready unless it is draining, and reports whether it did. A stop or a hand-over that began meanwhile is never
// undone, so a client that reads ready knows the listener had not started to close.
func (c *controlState) ready() bool {
	ready := StateReady
	for {
		now := c.state.Load()
		if now != nil && *now == StateDraining {
			return false
		}
		if c.state.CompareAndSwap(now, &ready) {
			return true
		}
	}
}

// Peer is the process at the other end of a control connection.
type Peer struct {
	// Subject is the verified same-user identity of the peer, such as uid:1000 or sid:S-1-5-21-..., or empty when it could not be
	// verified.
	Subject string
	// PID is the peer process the operating system recorded for the connection, or zero when it could not tell.
	PID int
	// Agent reports whether the peer is a process spawned by icebath for the agent (commands,
	// background jobs, tool servers, extensions, hooks, or scheduled scripts).
	Agent bool
	// Seated reports whether a non-agent peer has a live controlling terminal opened by the user.
	Seated bool
}

func (c *controlState) get() string {
	if state := c.state.Load(); state != nil {
		return *state
	}
	return StateStarting
}

// controlName returns the short hash naming a settings folder's control channel.
func controlName(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Resolved(filepath.Clean(dir))))
	return hex.EncodeToString(sum[:8])
}

// answer handles one request line from peer and returns one response line. It never fails: every problem is an error response. release
// is set when the answer hands the settings folder over to the peer, which the control channel then closes before it closes the
// connection, so the peer reads the end of the connection only once the channel is free.
func (s *Server) answer(raw []byte, peer Peer) (reply []byte, release bool) {
	var request ControlRequest
	response := ControlResponse{Protocol: ControlProtocol}
	result, err := func() (any, error) {
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, errors.New("The request must be one JSON object.")
		}
		response.ID = request.ID
		switch request.Verb {
		case VerbIdentify:
			return s.Identity(), nil
		case VerbStatus:
			var health Health
			if hosted := s.hosted.Load(); hosted == nil || !hosted.drained.Load() {
				health = s.Health(context.Background())
			}
			tickets := s.tickets.Load()
			return Status{Protocol: ControlProtocol, State: s.control.get(), Well: health.Well(), Address: health.At, Since: health.Since,
				Problems: health.Problems, Answered: time.Now(), PID: os.Getpid(), Attaching: tickets != nil && tickets.Outstanding()}, nil
		case VerbTicket:
			return s.ticket(raw, peer)
		case VerbYield:
			return s.yield(peer, request.Params)
		}
		response.Code = "unknown_verb"
		return nil, fmt.Errorf("The verb %q is unknown. Use %s, %s, %s or %s.", request.Verb, VerbIdentify, VerbStatus, VerbTicket,
			VerbYield)
	}()
	if err == nil {
		response.Result, err = json.Marshal(result)
	}
	if err != nil {
		response.Error, response.Result = err.Error(), nil
	} else {
		response.OK = true
	}
	encoded, _ := json.Marshal(response)
	if len(encoded) > controlResponseMost {
		encoded, _ = json.Marshal(ControlResponse{Protocol: ControlProtocol, ID: response.ID, Code: "response_too_large",
			Error: "The answer is too large for the control channel."})
	}
	return append(encoded, '\n'), response.OK && request.Verb == VerbYield
}

// Identity says which server run this is, where it listens and what it serves. It is the VerbIdentify answer.
func (s *Server) Identity() Identity {
	at, since := s.bound()
	embedded := false
	if hosted := s.hosted.Load(); hosted != nil && at == "" {
		embedded = true
		if !hosted.drained.Load() {
			at, since = hosted.address, hosted.since
		}
	}
	// The service manager of a program that runs this server is that program's, never this server's.
	supervisor := install.Supervised().Kind
	if s.Embedded() {
		supervisor = ""
	}
	build := install.Running()
	return Identity{Protocol: ControlProtocol, Instance: s.control.id(), PID: os.Getpid(), State: s.control.get(), Version: build.Version,
		Commit: build.Commit, Folder: Folder(s.config.Dir()), Address: at, Since: since, Supervisor: supervisor,
		Profiles: slices.Clone(s.config.Profiles()), Embedded: embedded}
}

// strict decodes data into v, refusing unknown keys and trailing data.
func strict(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

// agentTicket is returned when an agent process requests a ticket beyond read-only interactive access.
const agentTicket = "Processes started by the agent can only obtain read-only session tickets, not tickets acting on your or " +
	"another user's behalf. Request it from a terminal you opened yourself."

// ticket mints a single-use ticket for a verified peer. Strict envelope decoding rejects requests
// relayed from other protocols (such as HTTP with browser origins). Agent peers receive only
// read-only interactive tickets and cannot impersonate login subjects.
func (s *Server) ticket(raw []byte, peer Peer) (any, error) {
	subject := peer.Subject
	tickets := s.tickets.Load()
	switch {
	case subject == "":
		return nil, errors.New("Tickets are minted only for a verified process of this account.")
	case tickets == nil:
		return nil, ErrTicketDisabled
	}
	var request ControlRequest
	if err := strict(raw, &request); err != nil || request.Protocol != ControlProtocol {
		return nil, errors.New("The ticket request must be the protocol " + strconv.Itoa(ControlProtocol) + " envelope and nothing else.")
	}
	var ask TicketAsk
	if !bytes.HasPrefix(bytes.TrimSpace(request.Params), []byte{'{'}) || strict(request.Params, &ask) != nil || ask.Profile == "" ||
		ask.Instance == "" || ask.Purpose == "" || ask.RestartWait != nil && *ask.RestartWait != "refuse" {
		return nil, errors.New("The ticket request needs a profile, an instance and a purpose, and nothing else.")
	}
	if ask.Instance != tickets.Instance() {
		return nil, errors.New("The server instance changed. Identify it again before asking for a ticket.")
	}
	if peer.Agent && (ask.Subject != "" || ask.Purpose != PurposeInteractive) {
		return nil, errors.New(agentTicket)
	}
	if ask.Subject != "" {
		if !loginSubject(ask.Subject) {
			return nil, errors.New("A named ticket subject must be a login subject of the form " + LoginSubjectPrefix +
				`["provider","issuer","user"].`)
		}
		subject = ask.Subject
	}
	text, err := tickets.Mint(ask.Profile, subject, ask.Purpose, ask.Scope, ask.RestartWait != nil, peer)
	if err != nil {
		return nil, err
	}
	return TicketAnswer{Ticket: text, Expires: int(TicketLife / time.Second), Instance: tickets.Instance(), Profile: ask.Profile,
		Protocol: ControlProtocol}, nil
}

// Mint mints a single-use ticket for a helper of the client whose ticket authenticated the request in ctx, for profile, purpose and
// scope as the control channel mints one (Tickets.Mint). The ticket carries that client's standing and never more: its subject, its
// process, its agent mark and its seat. A ticket this process asked its own control channel for would carry the seat of this process.
// A request no ticket authenticated is refused with ErrTicketBinding.
func (s *Server) Mint(ctx context.Context, profile, purpose, scope string) (TicketAnswer, error) {
	grant, ticketed := Granted(ctx)
	tickets := s.tickets.Load()
	switch {
	case !ticketed:
		return TicketAnswer{}, ErrTicketBinding
	case tickets == nil:
		return TicketAnswer{}, ErrTicketDisabled
	}
	text, err := tickets.Mint(profile, grant.Subject, purpose, scope, false, Peer{Subject: grant.Subject, PID: grant.PID,
		Agent: grant.Agent, Seated: grant.Seated})
	if err != nil {
		return TicketAnswer{}, err
	}
	return TicketAnswer{Ticket: text, Expires: int(TicketLife / time.Second), Instance: tickets.Instance(), Profile: profile,
		Protocol: ControlProtocol}, nil
}

// serveControl answers one control connection: one bounded request line and one response line. The control channel closes the
// connection afterwards, and closes itself first when the answer reports release.
func (s *Server) serveControl(conn io.ReadWriter, deadline func(time.Time), peer func() Peer) (release bool) {
	deadline(time.Now().Add(controlIO))
	line, err := readLine(conn, controlRequestMost)
	if err != nil {
		return false
	}
	reply, release := s.answer(line, s.judged(peer()))
	deadline(time.Now().Add(controlIO))
	// A hand-over stands once answered, even when the peer left before reading it: the channel is free for the next server either way.
	conn.Write(reply)
	return release
}

// readLine reads one newline-terminated line of at most most bytes.
func readLine(r io.Reader, most int) ([]byte, error) {
	line, err := bufio.NewReader(io.LimitReader(r, int64(most)+1)).ReadBytes('\n')
	if len(line) > most {
		return nil, errors.New("The control message is too large.")
	}
	if err != nil {
		return nil, err
	}
	return bytes.TrimRight(line, "\r\n"), nil
}

// Query sends one request to the server serving the settings folder dir over its private control channel and decodes the result into
// result. It fails with ErrControlAbsent when no server listens, ErrControlInaccessible or a *RefusedOwner when one listens beyond
// this process's reach, and a deadline error when the server does not answer in time.
func Query(ctx context.Context, dir, verb string, params, result any) error {
	return query(ctx, dir, verb, params, result, false)
}

// query is Query. With released set it also waits, within ctx, for the server to close the connection after its answer, which a server
// that hands the settings folder over does only once its control channel is closed.
func query(ctx context.Context, dir, verb string, params, result any, released bool) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, controlWait)
		defer cancel()
	}
	request := ControlRequest{Protocol: ControlProtocol, Verb: verb}
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return err
		}
		request.Params = encoded
	}
	line, err := json.Marshal(request)
	if err != nil {
		return err
	}
	reply, err := dialControl(ctx, dir, append(line, '\n'), released)
	if err != nil {
		return err
	}
	var response ControlResponse
	if err := json.Unmarshal(reply, &response); err != nil {
		return fmt.Errorf("The icebath server returned a non-JSON response on the control channel: %w", err)
	}
	if !response.OK {
		return &ControlError{Code: response.Code, Message: response.Error}
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(response.Result, result)
}

// ControlError is a refusal the server answered on the control channel.
type ControlError struct {
	Code, Message string
}

func (e *ControlError) Error() string {
	return e.Message
}

// startControl opens the control channel for the settings folder and serves it until ctx ends, returning a function that closes it.
func (s *Server) startControl(ctx context.Context) (func(), error) {
	stop, err := listenControl(ctx, s.config.Dir(), s.serveControl)
	if err != nil {
		return nil, err
	}
	log.Debug().Str("folder", s.config.Dir()).Msg("Serving the local control channel")
	return stop, nil
}

// Instance returns the random ID of this server run, which the control channel reports and tickets bind.
func (s *Server) Instance() string {
	return s.control.id()
}

// Names of the control channel's nodes: the socket in the settings folder, the file naming a fallback socket for a folder whose path
// is too long for one, and the fallback socket inside a private folder whose name starts with FallbackPrefix.
const (
	ControlSocket  = "server.sock"
	ControlPointer = "server.sock.path"
	FallbackSocket = "control.sock"
	FallbackPrefix = "icebath-"
)

// controlPath is the control socket path a settings folder uses when it fits the socket path limit.
func controlPath(dir string) string {
	return filepath.Join(dir, ControlSocket)
}

// controlPointer is the file naming the fallback control socket of a folder whose own path is too long for a socket.
func controlPointer(dir string) string {
	return filepath.Join(dir, ControlPointer)
}
