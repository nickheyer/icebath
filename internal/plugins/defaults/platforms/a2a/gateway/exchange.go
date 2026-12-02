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

	"github.com/nickheyer/icebath/v2/internal/config"
	a2aconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often an icebath whose agents another icebath of this computer takes the requests of looks to listen at their address itself, and
// how long a server that stops gets to end the requests under way
const (
	takeEvery = 5 * time.Second
	closeWait = 5 * time.Second
)

// Headers an inbox takes a request with: the key that lets it in, and the address the request came from
const (
	keyHeader    = "X-Icebath-Inbox"
	callerHeader = "X-Icebath-Caller"
)

// Transport that hands requests to the inbox of another icebath of this computer, never through a proxy
var inboxTransport = &http.Transport{DialContext: httpx.Dial}

// What an icebath of this computer writes of each agent it serves at an address, for the others: whose agent it is, its name and its
// path, and while another icebath listens at the address, the inbox that one hands the agent's requests to and the key the inbox takes
type seat struct {
	Profile string `json:"profile"`
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Inbox   string `json:"inbox,omitempty"`
	Key     string `json:"key,omitempty"`
}

// The agents served at one host and port, each under a path of its own. This icebath listens at the address, or another of this computer
// does and hands this one the requests of its agents through an inbox of this one, which looks every little while to listen itself
type exchange struct {
	owner *Agents
	// Address as it was asked for, and as it was taken, which names the port picked when the one asked for was zero
	asked, address string
	// Address as the settings of the agent that opened it write it, every ${NAME} kept: what is told of it
	said string
	// Folder where every icebath of this computer that serves agents at the address seats them, none for an address of any free port, which
	// no other icebath shares
	shared string

	mu     sync.Mutex
	agents map[string]*agent
	// Locks of the paths of the agents served here, by path, held while they are
	held map[string]func()
	// What serves the address while this icebath listens at it, and the lock it holds while it does
	listener net.Listener
	server   *http.Server
	lease    func()
	// What the icebath that listens hands requests to while another does: the server, its address and the key it takes
	inbox    *http.Server
	box, key string
	// Ends the looks to listen at the address
	stop context.CancelFunc
}

// Serves the agent at the address: listened at by this icebath when no other of this computer listens there, the agent's requests
// otherwise taken through an inbox of this one. The agent of each profile there is served under a path no other agent there has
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

// Opens the address: listened at when no other icebath of this computer listens there, else through an inbox. Said is the address as
// the settings write it, what is told of it. The lock held
func (s *Agents) start(address, said string, cfg *config.Config) (*exchange, error) {
	e := &exchange{owner: s, asked: address, address: address, said: said, agents: map[string]*agent{}, held: map[string]func(){}}
	if _, port, err := net.SplitHostPort(address); err == nil && port != "0" {
		e.shared = filepath.Join(cfg.Dir(), "gateway", a2aconfig.Name, spot(address))
		release, free, err := fsx.TryLock(filepath.Join(e.shared, "listener.lock"))
		if err != nil {
			return nil, fmt.Errorf("A2A can't tell whether another icebath of this computer listens at %s: %w. Check that icebath may write to "+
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

// Forgets the exchange under every address it is open by. The lock held
func (s *Agents) drop(e *exchange) {
	maps.DeleteFunc(s.open, func(_ string, open *exchange) bool { return open == e })
}

// Whether the address as a person is told it is not the address it comes to, as the settings write it with a reference: nothing told of it
// then names the address it comes to, not even inside the path of the folder kept for it
func (e *exchange) hides(said string) bool {
	return said != e.asked
}

// Folder kept for the address as a person is told it: its own, or the folder of every address when its own is named after an address that
// is told as it is written
func (e *exchange) folder(said string) string {
	if e.hides(said) {
		return filepath.Dir(e.shared)
	}
	return e.shared
}

// What went wrong with a file of the folder of the address as a person is told it: without the path, which names the address, when the
// address is told as it is written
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

// Name of the folder of an address, or of the files of a path, that holds no mark a file name can't
func spot(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, name)
}

// File of the folder of the address for the agent of the path, of the kind the ending says
func (e *exchange) file(slug, ending string) string {
	return filepath.Join(e.shared, "agent-"+spot(slug)+ending)
}

// The seat a file holds, false for a file that is not there or holds none
func readSeat(path string) (seat, bool) {
	var at seat
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &at) != nil {
		return seat{}, false
	}
	return at, true
}

// Logger of what the servers have to say of requests that broke off and the like, which only a developer reads
func quiet() *stdlog.Logger {
	return stdlog.New(hushed{}, "", 0)
}

// Writer of that logger, which takes each line it is handed as a debug record of the process's log
type hushed struct{}

func (hushed) Write(line []byte) (int, error) {
	log.Debug().Msg(string(bytes.TrimSuffix(line, []byte{'\n'})))
	return len(line), nil
}

// Listens at the address asked for, every agent served here told when the server stops on its own. The lock held, or the exchange new
func (e *exchange) listen() error {
	host, _, _ := net.SplitHostPort(e.asked)
	network := "tcp4"
	if strings.Contains(host, ":") {
		network = "tcp"
	}
	listener, err := net.Listen(network, e.asked)
	if err != nil {
		return fmt.Errorf("A2A can't listen at %s: %w. Stop the program that uses the address, or change the port in /settings a2a.", e.said,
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

// Opens the inbox that the icebath listening at the address hands the requests of the agents served here to, and starts looking every
// little while to listen at the address itself. The exchange new
func (e *exchange) lodge() error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("A2A can't take the requests another icebath of this computer hands on from %s: %w.", e.said, err)
	}
	e.inbox = &http.Server{Handler: http.HandlerFunc(e.inboxed), ReadHeaderTimeout: 10 * time.Second, ErrorLog: quiet()}
	e.box, e.key = listener.Addr().String(), rand.Text()
	go e.inbox.Serve(listener)
	looking, stop := context.WithCancel(context.Background())
	e.stop = stop
	go e.keep(looking)
	return nil
}

// Takes a request the icebath that listens at the address handed on: one that shows the key, as from the address it came to that one from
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

// Looks every little while to listen at the address, until this icebath does or no longer serves there
func (e *exchange) keep(ctx context.Context) {
	ticker := time.NewTicker(takeEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if e.take() {
				return
			}
		}
	}
}

// Listens at the address once no other icebath of this computer does, the requests of the agents served here then taken without the
// inbox; whether this icebath listens now
func (e *exchange) take() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.listener != nil {
		return true
	}
	release, free, err := fsx.TryLock(filepath.Join(e.shared, "listener.lock"))
	if err != nil || !free {
		return false
	}
	if err := e.listen(); err != nil {
		release()
		log.Warn().Str("address", e.said).Err(err).Msg("A2A could not listen at an address another icebath of this computer let go of")
		return false
	}
	e.lease = release
	for _, a := range e.agents {
		if err := e.sit(a); err != nil {
			log.Warn().Str("address", e.said).Err(e.failed(e.said, err)).
				Msg("A2A could not seat an agent for the other icebaths of this computer")
		}
	}
	inbox := e.inbox
	e.inbox = nil
	go halt(inbox)
	return true
}

// Writes the seat of the agent for the other icebaths of this computer. The lock held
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

// Serves the agent here, unless an agent of this icebath or of another of this computer is served under its path already
func (e *exchange) admit(a *agent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Where the agent is told it would be served, as its settings write it
	where := "the top of " + a.said
	if a.slug != "" {
		where = "the path " + a.shownSlug + " of " + a.said
	}
	if other := e.agents[a.slug]; other != nil {
		return fmt.Errorf("The profile %s serves its agent at %s already. Give this profile a path or a port of its own in /settings a2a.",
			other.link.Profile(), where)
	}
	if e.shared != "" {
		release, free, err := fsx.TryLock(e.file(a.slug, ".lock"))
		if err != nil {
			return fmt.Errorf("A2A can't tell whether another icebath of this computer serves an agent at %s: %w. Check that icebath may "+
				"write to %s.", where, e.failed(a.said, err), e.folder(a.said))
		}
		if !free {
			holder := "Another profile"
			if at, ok := readSeat(e.file(a.slug, ".json")); ok && at.Profile != "" {
				holder = "The profile " + at.Profile
			}
			return fmt.Errorf("%s serves its agent at %s already, in another icebath of this computer. Give this profile a path or a port "+
				"of its own in /settings a2a.", holder, where)
		}
		if err := e.sit(a); err != nil {
			release()
			return fmt.Errorf("A2A can't seat this profile's agent for the other icebaths of this computer: %w. Check that icebath may write "+
				"to %s.", e.failed(a.said, err), e.folder(a.said))
		}
		e.held[a.slug] = release
	}
	a.exchange = e
	e.agents[a.slug] = a
	return nil
}

// Stops serving the agent, and serving at the address once no agent of this icebath is served there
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

// Stops serving at the address: the looks to listen there end, the server and the inbox stop once the requests under way end or after a
// few seconds, and the locks of the address are let go of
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

// Stops the server once the requests under way end, or after a few seconds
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

// The agent of this icebath a request is for and the path under it: the agent whose path the request starts with, else the one at the
// top; nil when neither is served here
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

// The agent of this icebath a request names by the tenant it carries, nil when it names none that is served here
func (e *exchange) tenant(name string) *agent {
	e.mu.Lock()
	defer e.mu.Unlock()
	if name == "" {
		return nil
	}
	return e.agents[name]
}

// The address the exchange is served at, which names the port picked when the one asked for was zero
func (e *exchange) Addr() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.address
}

// The seat of the agent another icebath of this computer serves under the path here, false when none does, or when this icebath does not
// listen at the address, as only the one that listens hands requests on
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
	// A seat whose icebath is gone holds no lock any more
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

// Hands the request on to the icebath of this computer that serves the agent of the path here, the body given when it was read already
// and the path given when it is to change; false when no other icebath serves one there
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
			// What the proxy in front of icebath said of the address the request came to, which the agent's card names
			for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Proto"} {
				if value := p.In.Header.Get(name); value != "" {
					p.Out.Header.Set(name, value)
				}
			}
			p.Out.Header.Set(keyHeader, at.Key)
			p.Out.Header.Set(callerHeader, caller(p.In))
		},
		Transport: inboxTransport,
		ErrorLog:  quiet(),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			reply(w, http.StatusBadGateway, failure(nil, errInternal, "the icebath that serves this agent did not answer"))
		},
	}
	proxy.ServeHTTP(w, out)
	return true
}

// The agents served at the address: those of this icebath, and those of the other icebaths of this computer it hands requests on to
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

// One agent served at an address as the health of the address lists it, local for one of this icebath
func listed(slug, name, address, profile string, local bool) object {
	entry := object{"slug": strs.Filled(slug, "default"), "name": name, "url": address, "tenant": nil, "profile": profile, "local": local}
	if slug != "" {
		entry["tenant"] = slug
	}
	return entry
}
