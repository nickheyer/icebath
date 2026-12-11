package gateway

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
)

// ingress holds the HTTP handlers links publish on the shared webhook listener, keyed by profile and then platform name.
type ingress struct {
	mu       sync.Mutex
	handlers map[string]map[string]published
	// External base URL of the shared listener, or "" while none listens; nil until the webhook listener hands it over.
	base func() string
	// Address each link's chat app console must call for its webhooks, keyed by profile and then platform name (Link.Served).
	served map[string]map[string]servedAt
}

// servedAt is the webhook address one link recorded.
type servedAt struct {
	address string
	// Link that recorded the address; only its own close forgets it.
	link *Link
}

// published is one link's handler on the shared webhook listener.
type published struct {
	handler http.Handler
	// Link that published the handler; only its own close withdraws it.
	link *Link
	// URL prefix Publish returned, so a link announced under an outdated address is reconnected (rebase).
	told string
}

// SetIngress hands over the shared listener's external base URL source, used by Link.Publish to report where a link is served.
func (g *Gateway) SetIngress(base func() string) {
	g.ingress.mu.Lock()
	g.ingress.base = base
	g.ingress.mu.Unlock()
}

// Published returns a handler serving every route the links of profile published. A *http.ServeMux is asked by its patterns, in
// platform name order, and serves the request when one matches; a mux that routes the path for another method answers 405 itself. Other
// handlers are tried after the muxes, in name order, and one that answers 404 passes the request on to the next. It answers 404 when no
// handler serves the path, and returns nil when no link of profile published one, so another profile's handler is never used.
func (g *Gateway) Published(profile string) http.Handler {
	g.ingress.mu.Lock()
	own := g.ingress.handlers[profile]
	var muxes []*http.ServeMux
	var others []http.Handler
	for _, name := range slices.Sorted(maps.Keys(own)) {
		if mux, ok := own[name].handler.(*http.ServeMux); ok {
			muxes = append(muxes, mux)
		} else {
			others = append(others, own[name].handler)
		}
	}
	g.ingress.mu.Unlock()
	if len(muxes) == 0 && len(others) == 0 {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, mux := range muxes {
			if _, pattern := mux.Handler(r); pattern != "" {
				mux.ServeHTTP(w, r)
				return
			}
			// A mux without a pattern for the request answers 404 when no pattern routes the path, which passes it on, and 405 when one
			// routes it for other methods, which is the answer: the path belongs to that chat app.
			if owned(mux, w, r) {
				return
			}
		}
		for i, handler := range others {
			if i == len(others)-1 {
				handler.ServeHTTP(w, r)
				return
			}
			if owned(handler, w, r) {
				return
			}
		}
		http.Error(w, "No chat app of this profile serves this path.", http.StatusNotFound)
	})
}

// Publish serves handler on the shared webhook listener under /p/<profile>/ until the link closes, and returns that external URL prefix,
// or "" while no shared listener is up. The handler is published either way: it is served once a listener starts, and the gateway then
// reconnects the link so the chat app registers or reports its new address. A detached link publishes nothing.
func (l *Link) Publish(handler http.Handler) string {
	if l.host == nil || handler == nil {
		return ""
	}
	g, profile, name := l.host, l.Profile(), l.Platform.Name
	g.ingress.mu.Lock()
	base := g.ingress.base
	g.ingress.mu.Unlock()
	told := ""
	if base != nil {
		told = prefixOf(base(), profile)
	}
	g.ingress.mu.Lock()
	if g.ingress.handlers == nil {
		g.ingress.handlers = map[string]map[string]published{}
	}
	if g.ingress.handlers[profile] == nil {
		g.ingress.handlers[profile] = map[string]published{}
	}
	g.ingress.handlers[profile][name] = published{handler: handler, link: l, told: told}
	g.ingress.mu.Unlock()
	context.AfterFunc(l.ctx, func() {
		g.ingress.mu.Lock()
		defer g.ingress.mu.Unlock()
		// A newer link of the same platform may have replaced this handler already.
		if own := g.ingress.handlers[profile]; own != nil && own[name].link == l {
			delete(own, name)
			if len(own) == 0 {
				delete(g.ingress.handlers, profile)
			}
		}
	})
	return told
}

// Served records the external address the chat app's console must call for this link's webhooks: the prefix Publish returned plus the
// app's own path, a public address the person configured, or the address of the app's own listener (ServedOwn). Status.Webhook
// reports it until the link closes; a reconnecting link records its address again.
func (l *Link) Served(address string) {
	if address = strings.TrimSpace(address); l.host == nil || address == "" {
		return
	}
	g, profile, name := l.host, l.Profile(), l.Platform.Name
	g.ingress.mu.Lock()
	if g.ingress.served == nil {
		g.ingress.served = map[string]map[string]servedAt{}
	}
	if g.ingress.served[profile] == nil {
		g.ingress.served[profile] = map[string]servedAt{}
	}
	again := g.ingress.served[profile][name].link == l
	g.ingress.served[profile][name] = servedAt{address: address, link: l}
	g.ingress.mu.Unlock()
	if again {
		return
	}
	context.AfterFunc(l.ctx, func() {
		g.ingress.mu.Lock()
		defer g.ingress.mu.Unlock()
		// A newer link of the same platform may have recorded its own address already.
		if own := g.ingress.served[profile]; own != nil && own[name].link == l {
			delete(own, name)
			if len(own) == 0 {
				delete(g.ingress.served, profile)
			}
		}
	})
}

// ServedOwn records the address of the link's own listener, bound at bound as Serve returned it, for path: http://<host>:<port><path>.
// A listener on every interface is named by this computer's host name, which a tunnel or proxy in front of it forwards to.
func (l *Link) ServedOwn(bound, path string) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(bound))
	if err != nil {
		return
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		if host, err = os.Hostname(); err != nil || host == "" {
			host = "localhost"
		}
	}
	l.Served("http://" + net.JoinHostPort(host, port) + "/" + strings.TrimLeft(path, "/"))
}

// webhook returns the webhook address link recorded, or "" when it recorded none or a newer link replaced it.
func (g *Gateway) webhook(link *Link) string {
	g.ingress.mu.Lock()
	defer g.ingress.mu.Unlock()
	if at := g.ingress.served[link.Profile()][link.Platform.Name]; at.link == link {
		return at.address
	}
	return ""
}

// prefixOf returns the external URL prefix of profile's routes under the shared listener base URL, or "" while none listens.
func prefixOf(base, profile string) string {
	if base = strings.TrimRight(strings.TrimSpace(base), "/"); base == "" {
		return ""
	}
	return base + "/p/" + url.PathEscape(profile)
}

// rebase reconnects connected links whose handler was announced under a shared listener address that is no longer current (the
// listener started, stopped or moved after they connected), so each chat app registers or reports the address it is served on now.
func (g *Gateway) rebase() {
	g.ingress.mu.Lock()
	base, held := g.ingress.base, len(g.ingress.handlers) > 0
	g.ingress.mu.Unlock()
	if !held {
		return
	}
	root := ""
	if base != nil {
		root = base()
	}
	var stale []*Link
	g.ingress.mu.Lock()
	for profile, own := range g.ingress.handlers {
		for _, entry := range own {
			if entry.told != prefixOf(root, profile) {
				stale = append(stale, entry.link)
			}
		}
	}
	g.ingress.mu.Unlock()
	for _, link := range stale {
		key := linkKey{link.Profile(), link.Platform.Name}
		link.mu.Lock()
		connected := link.state == Connected
		link.mu.Unlock()
		g.mu.Lock()
		current := g.links[key] == link
		if current && connected {
			delete(g.links, key)
		}
		g.mu.Unlock()
		if !current || !connected {
			continue
		}
		link.Log().Info().Msg("Reconnecting the chat app because the shared webhook listener address changed")
		g.drop(link)
		g.ensure(key, link.Config, link.Platform)
	}
}

// owned serves r with handler and reports whether handler answered it: any response but a 404, which is dropped so the request can go
// to the next handler with nothing written.
func owned(handler http.Handler, w http.ResponseWriter, r *http.Request) bool {
	held := &declined{w: w, header: w.Header().Clone()}
	handler.ServeHTTP(held, r)
	// A handler that wrote nothing answered 200, as net/http would send it.
	held.WriteHeader(http.StatusOK)
	return held.status != http.StatusNotFound
}

// declined holds a published handler's response until it is known not to be a 404, so a path the handler does not serve passes to
// the next handler with nothing written. A 404 response and its body are dropped.
type declined struct {
	w http.ResponseWriter
	// Headers the handler sets before its response is committed.
	header http.Header
	status int
	// True once the response went to w.
	passed bool
}

func (d *declined) Header() http.Header {
	if d.passed {
		return d.w.Header()
	}
	return d.header
}

func (d *declined) WriteHeader(status int) {
	if d.status != 0 {
		return
	}
	d.status = status
	if status != http.StatusNotFound {
		live := d.w.Header()
		clear(live)
		maps.Copy(live, d.header)
		d.w.WriteHeader(status)
		d.passed = true
	}
}

func (d *declined) Write(p []byte) (int, error) {
	if d.status == 0 {
		d.WriteHeader(http.StatusOK)
	}
	if d.passed {
		return d.w.Write(p)
	}
	return len(p), nil
}

// Flush passes a flush through once the response is committed.
func (d *declined) Flush() {
	if flusher, ok := d.w.(http.Flusher); ok && d.passed {
		flusher.Flush()
	}
}
