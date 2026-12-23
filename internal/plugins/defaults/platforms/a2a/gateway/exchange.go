package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	stdlog "log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// takeEvery is the retry delay after a failed lock acquisition, and closeWait bounds HTTP server shutdown.
const (
	takeEvery = 5 * time.Second
	closeWait = 5 * time.Second
)

// Internal forwarding headers for local multi-process inbox routing.
const (
	keyHeader    = "X-Icebath-Inbox"
	callerHeader = "X-Icebath-Caller"
)

// forwarding returns the shared transport that connects directly to another local icebath inbox. Its environment holds no variable, so
// it never uses a proxy.
func forwarding() *http.Transport {
	return httpx.Transport(func(string) string { return "" })
}

// seat describes a locally served agent and its forwarding inbox when another icebath process owns the listener.
type seat struct {
	Profile string `json:"profile"`
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Inbox   string `json:"inbox,omitempty"`
	Key     string `json:"key,omitempty"`
}

// exchange serves agents at one address, listening there or taking requests through an inbox.
type exchange struct {
	owner *Agents
	// Requested listen address and bound address (including resolved port when asked was port 0).
	asked, address string
	// Configured address before variable expansion, used in user-facing messages and logs.
	said string
	// Shared lock/seat directory for this address across local icebath processes (empty for ephemeral port 0).
	shared string

	mu     sync.Mutex
	agents map[string]*agent
	// Per-slug file locks held while local agents are active.
	held map[string]func()
	// Active public HTTP listener, server, and listener lock lease when this process owns the port.
	listener net.Listener
	server   *http.Server
	lease    func()
	// Local forwarding inbox server, address, and shared secret used while another process owns the listener.
	inbox    *http.Server
	box, key string
	// Cancels the background goroutine waiting to acquire the listener lock.
	stop context.CancelFunc
}

// join registers agent a on address, listening directly or forwarding through an inbox when another process owns the port.
func (s *Agents) join(address string, a *agent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, made := s.open[address], false
	if e == nil {
		var err error
		if e, err = s.start(address, a.said, a.link.Config); err != nil {
			return err
		}
		made = true
	}
	if err := e.admit(a); err != nil {
		if made {
			s.drop(e)
			e.close()
		}
		return err
	}
	return nil
}

// start opens an exchange on address, taking the listener lock or starting a forwarding inbox. Caller must hold s.mu.
func (s *Agents) start(address, said string, cfg *config.Config) (*exchange, error) {
	e := &exchange{owner: s, asked: address, address: address, said: said, agents: map[string]*agent{}, held: map[string]func(){}}
	if _, port, err := net.SplitHostPort(address); err == nil && port != "0" {
		e.shared = filepath.Join(cfg.Dir(), "gateway", a2aconfig.Name, spot(address))
		release, free, err := fsx.TryLock(filepath.Join(e.shared, "listener.lock"))
		if err != nil {
			return nil, fmt.Errorf("A2A could not check whether another icebath instance is listening at %s: %w. Ensure icebath can write to "+
				"%s.", said, e.failed(said, err), e.folder(said))
		}
		if !free {
			if err := e.lodge(); err != nil {
				return nil, err
			}
			s.open[address] = e
			return e, nil
		}
		e.lease = release
	}
	if err := e.listen(); err != nil {
		if e.lease != nil {
			e.lease()
		}
		return nil, err
	}
	s.open[e.address] = e
	if e.shared != "" {
		s.open[address] = e
	}
	return e, nil
}

// drop removes e from s.open across all registered keys. Caller must hold s.mu.
func (s *Agents) drop(e *exchange) {
	maps.DeleteFunc(s.open, func(_ string, open *exchange) bool { return open == e })
}

// hides reports whether said differs from the resolved address (e.g. contains an unexpanded env var).
func (e *exchange) hides(said string) bool {
	return said != e.asked
}

// folder returns the shared state directory safe to display in error messages without leaking expanded addresses.
func (e *exchange) folder(said string) string {
	if e.hides(said) {
		return filepath.Dir(e.shared)
	}
	return e.shared
}

// failed strips resolved paths from filesystem errors when said hides an env var reference.
func (e *exchange) failed(said string, err error) error {
	if !e.hides(said) {
		return err
	}
	if path, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("%s: %w", path.Op, path.Err)
	}
	if link, ok := errors.AsType[*os.LinkError](err); ok {
		return fmt.Errorf("%s: %w", link.Op, link.Err)
	}
	return err
}

// spot sanitizes an address or slug into a filesystem-safe identifier.
func spot(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, name)
}

// file returns the path for an agent lock or seat file under the shared exchange directory.
func (e *exchange) file(slug, ending string) string {
	return filepath.Join(e.shared, "agent-"+spot(slug)+ending)
}

// readSeat reads and decodes a seat file, returning false if missing or invalid.
func readSeat(path string) (seat, bool) {
	var at seat
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &at) != nil {
		return seat{}, false
	}
	return at, true
}

// quiet returns a stdlib logger that routes HTTP server errors to debug logs.
func quiet() *stdlog.Logger {
	return stdlog.New(hushed{}, "", 0)
}

// hushed adapts stdlib logger lines to zerolog debug entries.
type hushed struct{}

func (hushed) Write(line []byte) (int, error) {
	log.Debug().Msg(string(bytes.TrimSuffix(line, []byte{'\n'})))
	return len(line), nil
}

// listen binds e.asked and starts serving requests in the background.
func (e *exchange) listen() error {
	host, _, _ := net.SplitHostPort(e.asked)
	network := "tcp4"
	if strings.Contains(host, ":") {
		network = "tcp"
	}
	listener, err := net.Listen(network, e.asked)
	if err != nil {
		return fmt.Errorf("A2A cannot listen on %s: %w. Stop the process using that address or change the port in /settings a2a.", e.said,
			httpx.Unaddressed(err))
	}
	server := &http.Server{Handler: e, ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet()}
	e.listener, e.server, e.address = listener, server, listener.Addr().String()
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			e.mu.Lock()
			served := slices.Collect(maps.Values(e.agents))
			e.mu.Unlock()
			for _, one := range served {
				one.link.Lost(err)
			}
		}
	}()
	return nil
}

// lodge opens a loopback inbox server for forwarded requests and waits for the listener lock.
func (e *exchange) lodge() error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("A2A cannot open the local inbox for requests forwarded from %s: %w.", e.said, err)
	}
	e.inbox = &http.Server{Handler: http.HandlerFunc(e.inboxed), ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet()}
	e.box, e.key = listener.Addr().String(), rand.Text()
	go e.inbox.Serve(listener)
	looking, stop := context.WithCancel(context.Background())
	e.stop = stop
	go e.keep(looking)
	return nil
}

// inboxed validates internal forwarding headers and dispatches the request to e.ServeHTTP.
func (e *exchange) inboxed(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(keyHeader)), []byte(e.key)) != 1 {
		reply(w, http.StatusForbidden, object{"error": "forbidden"})
		return
	}
	if from := r.Header.Get(callerHeader); from != "" {
		r.RemoteAddr = net.JoinHostPort(from, "0")
	}
	r.Header.Del(keyHeader)
	r.Header.Del(callerHeader)
	e.ServeHTTP(w, r)
}

// keep waits for the listener lock and promotes this process to primary listener once acquired.
func (e *exchange) keep(ctx context.Context) {
	for {
		release, err := fsx.AwaitLock(ctx, filepath.Join(e.shared, "listener.lock"))
		switch {
		case err == nil:
			// Release the lock if the context was cancelled before we could use it.
			if e.take(ctx, release) {
				return
			}
		case ctx.Err() != nil:
			return
		default:
			log.Debug().Str("address", e.said).Err(e.failed(e.said, err)).Msg("A2A failed while waiting for listener lock")
		}
		// Back off before retrying lock acquisition or listen.
		pause := time.NewTimer(takeEvery)
		select {
		case <-ctx.Done():
			pause.Stop()
			return
		case <-pause.C:
		}
	}
}

// take binds the main listener under the acquired lock and shuts down the temporary inbox.
func (e *exchange) take(ctx context.Context, release func()) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.listener != nil || ctx.Err() != nil {
		release()
		return true
	}
	if err := e.listen(); err != nil {
		release()
		log.Warn().Str("address", e.said).Err(err).Msg("A2A failed to bind listener after lock release")
		return false
	}
	e.lease = release
	for _, a := range e.agents {
		if err := e.sit(a); err != nil {
			log.Warn().Str("address", e.said).Err(e.failed(e.said, err)).
				Msg("A2A failed to register agent seat file")
		}
	}
	inbox := e.inbox
	e.inbox = nil
	go halt(inbox)
	return true
}

// sit writes the seat file for a. Caller must hold e.mu.
func (e *exchange) sit(a *agent) error {
	at := seat{Profile: a.link.Profile(), Name: a.name, Slug: a.slug}
	if e.listener == nil {
		at.Inbox, at.Key = e.box, e.key
	}
	data, err := json.Marshal(at)
	if err != nil {
		return err
	}
	return fsx.Write(e.file(a.slug, ".json"), data, 0o600)
}

// admit registers agent a on this exchange if its slug is not already claimed locally or by another process.
func (e *exchange) admit(a *agent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Format display location from unexpanded settings.
	where := "the root of " + a.said
	if a.slug != "" {
		where = "the path " + a.shownSlug + " of " + a.said
	}
	if other := e.agents[a.slug]; other != nil {
		return fmt.Errorf("Profile %s already serves an agent at %s. Configure a different path or port in /settings a2a.",
			other.link.Profile(), where)
	}
	if e.shared != "" {
		release, free, err := fsx.TryLock(e.file(a.slug, ".lock"))
		if err != nil {
			return fmt.Errorf("A2A could not check whether another icebath instance serves an agent at %s: %w. Ensure icebath can "+
				"write to %s.", where, e.failed(a.said, err), e.folder(a.said))
		}
		if !free {
			holder := "Another profile"
			if at, ok := readSeat(e.file(a.slug, ".json")); ok && at.Profile != "" {
				holder = "Profile " + at.Profile
			}
			return fmt.Errorf("%s already serves an agent at %s in another icebath instance. Configure a different path or "+
				"port in /settings a2a.", holder, where)
		}
		if err := e.sit(a); err != nil {
			release()
			return fmt.Errorf("A2A could not register agent seat file: %w. Ensure icebath can write "+
				"to %s.", e.failed(a.said, err), e.folder(a.said))
		}
		e.held[a.slug] = release
	}
	a.exchange = e
	e.agents[a.slug] = a
	return nil
}

// leave removes agent a and closes the exchange if no local agents remain.
func (e *exchange) leave(a *agent) {
	s := e.owner
	s.mu.Lock()
	e.mu.Lock()
	if e.agents[a.slug] == a {
		delete(e.agents, a.slug)
		if release, ok := e.held[a.slug]; ok {
			os.Remove(e.file(a.slug, ".json"))
			release()
			delete(e.held, a.slug)
		}
	}
	none := len(e.agents) == 0
	e.mu.Unlock()
	if none {
		s.drop(e)
	}
	s.mu.Unlock()
	if none {
		e.close()
	}
}

// close ends the wait, the server and the inbox, and releases the address locks.
func (e *exchange) close() {
	e.mu.Lock()
	if e.stop != nil {
		e.stop()
	}
	servers := []*http.Server{e.server, e.inbox}
	e.server, e.inbox, e.listener = nil, nil, nil
	for slug, release := range e.held {
		os.Remove(e.file(slug, ".json"))
		release()
	}
	clear(e.held)
	lease := e.lease
	e.lease = nil
	e.mu.Unlock()
	for _, server := range servers {
		halt(server)
	}
	if lease != nil {
		lease()
	}
}

// halt gracefully shuts down server within closeWait, then forces close.
func halt(server *http.Server) {
	if server == nil {
		return
	}
	stopping, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	if server.Shutdown(stopping) != nil {
		server.Close()
	}
}

// routed resolves the local agent and trimmed subpath for path.
func (e *exchange) routed(path string) (*agent, string) {
	path, _, _ = strings.Cut(path, "?")
	head, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	e.mu.Lock()
	defer e.mu.Unlock()
	if found := e.agents[head]; found != nil && head != "" {
		return found, "/" + rest
	}
	return e.agents[""], path
}

// tenant returns the local agent matching name, or nil if none exists.
func (e *exchange) tenant(name string) *agent {
	e.mu.Lock()
	defer e.mu.Unlock()
	if name == "" {
		return nil
	}
	return e.agents[name]
}

// Addr returns the bound listener address.
func (e *exchange) Addr() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.address
}

// guest looks up an active seat hosted by another local icebath process when this exchange owns the main listener.
func (e *exchange) guest(slug string) (seat, bool) {
	e.mu.Lock()
	_, mine := e.held[slug]
	listening := e.listener != nil
	e.mu.Unlock()
	if e.shared == "" || mine || !listening {
		return seat{}, false
	}
	at, ok := readSeat(e.file(slug, ".json"))
	if !ok || at.Inbox == "" {
		return seat{}, false
	}
	// Verify the remote process still holds its lock.
	release, free, err := fsx.TryLock(e.file(slug, ".lock"))
	if err != nil {
		return seat{}, false
	}
	if free {
		release()
		return seat{}, false
	}
	host, _, err := net.SplitHostPort(at.Inbox)
	if err != nil || !loopback(host) {
		return seat{}, false
	}
	return at, true
}

// handOn forwards a request to another local icebath process hosting slug, returning false if none is active.
func (e *exchange) handOn(w http.ResponseWriter, r *http.Request, raw []byte, slug, path string) bool {
	at, ok := e.guest(slug)
	if !ok {
		return false
	}
	out := r.Clone(r.Context())
	if raw != nil {
		out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	}
	if path != "" {
		out.URL.Path, out.URL.RawPath = path, ""
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host, p.Out.Host = "http", at.Inbox, p.In.Host
			// Preserve forwarded host/proto headers so the target constructs accurate agent card URLs.
			for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Proto"} {
				if value := p.In.Header.Get(name); value != "" {
					p.Out.Header.Set(name, value)
				}
			}
			p.Out.Header.Set(keyHeader, at.Key)
			p.Out.Header.Set(callerHeader, caller(p.In))
		},
		Transport: forwarding(),
		ErrorLog:  quiet(),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			reply(w, http.StatusBadGateway, failure(nil, errInternal, "the icebath instance serving this agent did not respond"))
		},
	}
	proxy.ServeHTTP(w, out)
	return true
}

// summary lists all local and forwarded agents served on this exchange.
func (e *exchange) summary(r *http.Request) []any {
	e.mu.Lock()
	local := slices.Collect(maps.Values(e.agents))
	e.mu.Unlock()
	slices.SortFunc(local, func(x, y *agent) int { return strings.Compare(x.slug, y.slug) })
	out := []any{}
	for _, one := range local {
		out = append(out, listed(one.slug, one.name, one.base(r), one.link.Profile(), true))
	}
	if e.shared == "" {
		return out
	}
	entries, _ := os.ReadDir(e.shared)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "agent-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		at, ok := readSeat(filepath.Join(e.shared, entry.Name()))
		if !ok {
			continue
		}
		if at, ok = e.guest(at.Slug); ok {
			address := strings.TrimRight(origin(r), "/") + "/"
			if at.Slug != "" {
				address += at.Slug + "/"
			}
			out = append(out, listed(at.Slug, at.Name, address, at.Profile, false))
		}
	}
	return out
}

// listed formats an agent entry for the exchange health endpoint.
func listed(slug, name, address, profile string, local bool) object {
	entry := object{"slug": strs.Filled(slug, "default"), "name": name, "url": address, "tenant": nil, "profile": profile, "local": local}
	if slug != "" {
		entry["tenant"] = slug
	}
	return entry
}
