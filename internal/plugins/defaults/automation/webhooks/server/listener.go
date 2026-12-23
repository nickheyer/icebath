package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// keepEvery is the interval between inbox renewal and listener lease attempts.
const keepEvery = 5 * time.Second

// forwardLimit is the timeout when forwarding an event from the listener to a profile inbox.
const forwardLimit = 30 * time.Second

// How long a sender may take to send a request's headers and its whole body, and how long an idle kept-alive connection stays open, so
// slow or stalled senders cannot hold the listener's connections.
const (
	headerWait = 10 * time.Second
	readWait   = time.Minute
	idleWait   = 2 * time.Minute
)

// served returns an HTTP server for handler with the listener's read and idle limits.
func served(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: headerWait, ReadTimeout: readWait, IdleTimeout: idleWait}
}

// inboxClient posts events to profile inboxes without proxies or redirects so signed headers and secrets are never forwarded elsewhere.
var inboxClient = &http.Client{Transport: &http.Transport{DialContext: httpx.Dial},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// listenerStatus records the current listener address, bound socket address, and any startup error in the shared config directory.
type listenerStatus struct {
	Address string    `json:"address"`
	Bound   string    `json:"bound,omitempty"`
	Written string    `json:"written,omitempty"`
	Problem string    `json:"problem,omitempty"`
	At      time.Time `json:"at"`
}

// inbox stores the loopback address where the active process receives events for a profile.
type inbox struct {
	Address string `json:"address"`
}

// leasePath returns the listener lock file path in the shared config directory.
func (s *Service) leasePath() string {
	return filepath.Join(s.config.Dir(), "webhooks", "listener.lock")
}

// statusPath returns the listenerStatus file path in the shared config directory.
func (s *Service) statusPath() string {
	return filepath.Join(s.config.Dir(), "webhooks", "listener.json")
}

// inboxPath and inboxLock return the inbox metadata and lock file paths for a profile.
func inboxPath(cfg *config.Config) string { return filepath.Join(folder(cfg), "inbox.json") }
func inboxLock(cfg *config.Config) string { return filepath.Join(folder(cfg), "inbox.lock") }

// wanted returns the configured listener address with environment variables expanded.
func (s *Service) wanted() string {
	return strings.TrimSpace(s.config.GetString(webhooksconfig.Address))
}

// written returns the raw configured listener address with ${NAME} placeholders intact for display.
func (s *Service) written() string {
	return strings.TrimSpace(cast.ToString(s.config.Written(webhooksconfig.Address)))
}

// loopbackAt reports whether address has a loopback host.
func loopbackAt(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	switch strings.ToLower(host) {
	case "localhost", "ip6-localhost", "ip6-loopback":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loopback reports whether the active listener (and configured listener address) is strictly loopback.
func (s *Service) loopback() bool {
	s.mu.Lock()
	bound := s.bound
	s.mu.Unlock()
	if bound != "" {
		return loopbackAt(bound)
	}
	data, err := os.ReadFile(s.statusPath())
	if err == nil {
		var status listenerStatus
		if json.Unmarshal(data, &status) != nil || status.Bound == "" {
			return false
		}
		return loopbackAt(status.Bound) && loopbackAt(s.wanted())
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return loopbackAt(s.wanted())
}

// base returns the unexpanded base URL shown for webhook addresses, using Public if set.
func (s *Service) base() string {
	if public := strings.TrimRight(strings.TrimSpace(cast.ToString(s.config.Written(webhooksconfig.Public))), "/"); public != "" {
		return public
	}
	return "http://" + reachable(s.written())
}

// reachable converts wildcard listen addresses (0.0.0.0 or ::) to 127.0.0.1 for local connections.
func reachable(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// path returns the URL path for a webhook in profile.
func path(profile, name string) string {
	return "/p/" + url.PathEscape(profile) + "/webhooks/" + url.PathEscape(name)
}

// Service describes the webhooks service to the runner.
func (s *Service) Service() runner.Service {
	return runner.Service{Name: "webhooks", Title: "Webhooks", About: "Receives webhook events for this icebath's profiles",
		Limit: 2 * shutdownWait, Claims: true}
}

// Start maintains profile inboxes and the listener lease while webhooks are enabled, releasing both on shutdown.
func (s *Service) Start(ctx context.Context, _ *runner.Runner) error {
	defer func() {
		if err := s.release(); err != nil {
			log.Warn().Err(err).Msg("Failed to close webhook listener cleanly")
		}
		s.replays.Wait()
	}()
	// While webhooks are disabled, only settings changes trigger keep.
	changed := make(chan struct{}, 1)
	stop := s.config.Follow(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		s.keep(ctx)
		var t *time.Timer
		var timer <-chan time.Time
		if s.config.GetBool(webhooksconfig.Enabled) {
			t = time.NewTimer(keepEvery)
			timer = t.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer:
		}
		if t != nil {
			t.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// Unready returns a user-facing reason if webhooks are enabled and no listener is active, or "" when ready.
func (s *Service) Unready() string {
	if !s.config.GetBool(webhooksconfig.Enabled) {
		return ""
	}
	listening, _, _, written, problem := s.standing()
	switch {
	case listening:
		return ""
	case problem != "":
		return strs.Full(problem)
	}
	return "No icebath process is listening at " + written + " yet."
}

// shutdownWait is the graceful shutdown timeout for the listener and inbox servers.
const shutdownWait = 5 * time.Second

// release shuts down the listener and inbox servers, releases their locks, and removes inbox files.
func (s *Service) release() error {
	s.mu.Lock()
	public, inboxServer, release, bound := s.public, s.inbox, s.lease, s.bound
	s.public, s.bound, s.boundFor, s.inbox, s.lease, s.inboxAddress = nil, "", "", nil, nil, ""
	boxes := s.boxes
	s.boxes = map[string]func(){}
	s.mu.Unlock()
	var errs []error
	for _, server := range []*http.Server{public, inboxServer} {
		if server != nil {
			stop, cancel := context.WithTimeout(context.Background(), shutdownWait)
			errs = append(errs, server.Shutdown(stop))
			cancel()
		}
	}
	if release != nil {
		release()
		// The status is stamped again as the listener stops, so a watch in another process hears the lease end. The bound address stays,
		// since the loopback check reads it while no listener runs.
		s.say(listenerStatus{Address: s.wanted(), Bound: bound, Written: s.written()})
	}
	for profile, held := range boxes {
		os.Remove(inboxPath(s.config.In(profile)))
		held()
	}
	if release != nil || len(boxes) > 0 {
		s.raise("")
	}
	return errors.Join(errs...)
}

// Close shuts down the listener and inboxes and fails any pending coalesced events.
func (s *Service) Close() error {
	err := s.release()
	s.drop("", "icebath stopped before coalesced events were dispatched.")
	return err
}

// Stop releases the profile inbox and fails its pending coalesced events before profile directory changes.
func (s *Service) Stop(profile string) error {
	s.mu.Lock()
	release, held := s.boxes[profile]
	if held {
		os.Remove(inboxPath(s.config.In(profile)))
		release()
		delete(s.boxes, profile)
	}
	s.mu.Unlock()
	if held {
		s.raise(profile)
	}
	s.drop(profile, "Profile directory was moved or removed before coalesced events ran.")
	return nil
}

// keep renews profile inboxes and acquires the listener lease while enabled, or releases both when disabled.
func (s *Service) keep(ctx context.Context) {
	if !s.config.GetBool(webhooksconfig.Enabled) {
		if err := s.release(); err != nil {
			log.Warn().Err(err).Msg("Failed to close webhook listener when disabled")
		}
		return
	}
	profiles := s.host.Scheduled()
	s.inboxes(profiles)
	s.listen()
	// A new owner may never have seen the original pause, so no Resume reaches it.
	for _, profile := range profiles {
		if ctx.Err() != nil {
			return
		}
		if !s.paused(profile) {
			cfg := s.config.In(profile)
			s.replays.Go(func() { s.runHeldOf(ctx, cfg) })
		}
	}
}

// inboxes starts the local inbox server if needed and locks/writes inbox files for active profiles.
func (s *Service) inboxes(profiles []string) {
	// The profiles whose inbox opened or closed are told once the lock is released, since an inbox serves the profile's events.
	var moved []string
	defer func() {
		for _, profile := range moved {
			s.raise(profile)
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(profiles) > 0 && s.inbox == nil {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Warn().Err(err).Msg("Failed to open webhook inbox listener")
			return
		}
		server := served(s.mux(false))
		s.inbox, s.inboxAddress = server, listener.Addr().String()
		go server.Serve(listener)
	}
	for profile, release := range s.boxes {
		if !slices.Contains(profiles, profile) {
			os.Remove(inboxPath(s.config.In(profile)))
			release()
			delete(s.boxes, profile)
			moved = append(moved, profile)
		}
	}
	for _, profile := range profiles {
		if _, ok := s.boxes[profile]; ok {
			continue
		}
		cfg := s.config.In(profile)
		release, free, err := fsx.TryLock(inboxLock(cfg))
		if err != nil || !free {
			continue
		}
		data, _ := json.Marshal(inbox{Address: s.inboxAddress})
		if err := fsx.Write(inboxPath(cfg), data, 0o600); err != nil {
			release()
			continue
		}
		s.boxes[profile] = release
		moved = append(moved, profile)
	}
}

// inboxOf returns the active loopback inbox address for a profile, or false if none is running.
func inboxOf(cfg *config.Config) (string, bool) {
	release, free, err := fsx.TryLock(inboxLock(cfg))
	if err != nil {
		return "", false
	}
	if free {
		release()
		return "", false
	}
	data, err := os.ReadFile(inboxPath(cfg))
	if err != nil {
		return "", false
	}
	var box inbox
	if json.Unmarshal(data, &box) != nil {
		return "", false
	}
	host, _, err := net.SplitHostPort(box.Address)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return "", false
	}
	return box.Address, true
}

// listen acquires the listener lease if free (or rebinds when the configured address changed) and records the listening status or startup error.
func (s *Service) listen() {
	wanted := s.wanted()
	s.mu.Lock()
	var oldServer *http.Server
	var oldLease func()
	if s.public != nil {
		if s.boundFor == wanted {
			s.mu.Unlock()
			return
		}
		oldServer, oldLease = s.public, s.lease
		s.public, s.bound, s.boundFor, s.lease = nil, "", "", nil
	}
	s.mu.Unlock()
	if oldServer != nil {
		stop, cancel := context.WithTimeout(context.Background(), shutdownWait)
		_ = oldServer.Shutdown(stop)
		cancel()
	}
	if oldLease != nil {
		oldLease()
	}
	release, free, err := fsx.TryLock(s.leasePath())
	if err != nil || !free {
		return
	}
	address, written := s.wanted(), s.written()
	// Report invalid address settings instead of silently falling back to the default listener address.
	if err := tools.Unusable(s.config, webhooksconfig.Address, webhooksconfig.Public); err != nil {
		s.say(listenerStatus{Address: address, Written: written, Problem: err.Error()})
		release()
		return
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		s.say(listenerStatus{Address: address, Written: written, Problem: fmt.Sprintf("Could not listen on %s: %v. Choose another address "+
			"under Webhooks in /settings.", written, httpx.Unaddressed(err))})
		release()
		return
	}
	bound := listener.Addr().String()
	server := served(s.mux(true))
	s.mu.Lock()
	s.public, s.bound, s.boundFor, s.lease = server, bound, address, release
	s.mu.Unlock()
	s.say(listenerStatus{Address: address, Bound: bound, Written: written})
	s.raise("")
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		s.mu.Lock()
		if s.public == server {
			s.public, s.bound, s.boundFor, s.lease = nil, "", "", nil
			release()
		}
		s.mu.Unlock()
		s.say(listenerStatus{Address: address, Written: written, Problem: "Listener stopped: " + httpx.Unaddressed(err).Error()})
		s.raise("")
	}()
}

// say writes the listener status report and logs any startup error.
func (s *Service) say(status listenerStatus) {
	status.At = time.Now()
	data, _ := json.Marshal(status)
	if err := fsx.Write(s.statusPath(), data, 0o600); err != nil {
		log.Warn().Err(err).Msg("Failed to save webhook listener status")
	}
	if status.Problem != "" {
		log.Warn().Str("address", status.Written).Str("problem", status.Problem).Msg("Webhook listener failed to start")
	}
}

// standing returns the global listener state, active address, unexpanded setting, and any error.
func (s *Service) standing() (listening, here bool, address, written, problem string) {
	s.mu.Lock()
	here = s.public != nil
	s.mu.Unlock()
	listening = here
	if !here {
		if release, free, err := fsx.TryLock(s.leasePath()); err == nil {
			if free {
				release()
			} else {
				listening = true
			}
		}
	}
	var status listenerStatus
	if data, err := os.ReadFile(s.statusPath()); err == nil {
		json.Unmarshal(data, &status)
	}
	address, written = cmp.Or(status.Address, s.wanted()), cmp.Or(status.Written, s.written())
	if !listening {
		problem = status.Problem
	}
	return listening, here, address, written, problem
}

// mux builds the HTTP handler for the public listener (including /health) or the local inbox.
func (s *Service) mux(public bool) http.Handler {
	mux := http.NewServeMux()
	if public {
		mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
			answer(w, http.StatusOK, map[string]any{"status": "ok"})
		})
	}
	mux.HandleFunc("POST /p/{profile}/webhooks/{name}", func(w http.ResponseWriter, request *http.Request) {
		s.handle(w, request, public)
	})
	mux.HandleFunc("/p/{profile}/{rest...}", func(w http.ResponseWriter, request *http.Request) {
		s.shared(w, request, public)
	})
	return mux
}

// Base returns the external base URL of the shared listener while one is listening: the public address when set, otherwise the
// listen address with a wildcard host shown as loopback. It returns "" while no process listens.
func (s *Service) Base() string {
	if !s.config.GetBool(webhooksconfig.Enabled) {
		return ""
	}
	if listening, _, _, _, _ := s.standing(); !listening {
		return ""
	}
	if public := strings.TrimRight(strings.TrimSpace(s.config.GetString(webhooksconfig.Public)), "/"); public != "" {
		return public
	}
	return "http://" + reachable(s.wanted())
}

// shared serves /p/<profile>/<path> for chat apps a profile published on the shared listener: in this process when it runs the
// profile, otherwise through the inbox of the process that does. The forwarded request keeps its method, headers, query and body, and
// each chat app verifies it with that profile's own secrets.
func (s *Service) shared(w http.ResponseWriter, request *http.Request, public bool) {
	profile := request.PathValue("profile")
	cfg, err := s.config.Of(profile)
	if profile == "" || err != nil {
		answer(w, http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "Profile " + profile + " was not found."})
		return
	}
	if s.host.Claimed(profile) {
		s.mu.Lock()
		ingress := s.ingress
		s.mu.Unlock()
		var handler http.Handler
		if ingress != nil {
			handler = ingress.Published(profile)
		}
		if handler == nil {
			answer(w, http.StatusNotFound, map[string]any{"status": statusRefused,
				"reason": "No chat app of profile " + profile + " serves this path."})
			return
		}
		forwarded := request.Clone(request.Context())
		forwarded.URL.Path, forwarded.URL.RawPath = "/"+request.PathValue("rest"), ""
		forwarded.RequestURI = forwarded.URL.RequestURI()
		handler.ServeHTTP(w, forwarded)
		return
	}
	if !public {
		answer(w, http.StatusServiceUnavailable, map[string]any{"status": statusFailed,
			"reason": "This icebath instance no longer serves the profile. Retry the request."})
		return
	}
	address, ok := inboxOf(cfg)
	if !ok {
		answer(w, http.StatusServiceUnavailable, map[string]any{"status": statusFailed,
			"reason": "No icebath process is running profile " + profile + ". Retry later."})
		return
	}
	target := &url.URL{Scheme: "http", Host: address}
	proxy := &httputil.ReverseProxy{Transport: inboxClient.Transport, Rewrite: func(out *httputil.ProxyRequest) {
		out.SetURL(target)
		out.Out.Host = out.In.Host
		out.SetXForwarded()
	}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
		answer(w, http.StatusBadGateway, map[string]any{"status": statusFailed, "reason": "Profile runner did not respond. Retry the request."})
	}}
	proxy.ServeHTTP(w, request)
}

// answer writes a JSON response with status.
func answer(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

// handle validates the profile and body size, then routes an incoming webhook request.
func (s *Service) handle(w http.ResponseWriter, request *http.Request, public bool) {
	profile, name := request.PathValue("profile"), request.PathValue("name")
	cfg, err := s.config.Of(profile)
	if profile == "" || err != nil {
		answer(w, http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "Profile " + profile + " was not found."})
		return
	}
	limit := int64(cfg.GetInt(webhooksconfig.MaxBody))
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, limit))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			answer(w, http.StatusRequestEntityTooLarge, map[string]any{"status": statusRefused, "reason": "Request body exceeds the maximum size."})
			return
		}
		answer(w, http.StatusBadRequest, map[string]any{"status": statusRefused, "reason": "Failed to read request body."})
		return
	}
	if !public && !s.host.Claimed(profile) {
		answer(w, http.StatusServiceUnavailable, map[string]any{"status": statusFailed,
			"reason": "This icebath instance no longer serves the profile. Retry the request."})
		return
	}
	status, reply := s.route(request.Context(), cfg, name, request.Header, body, false)
	answer(w, status, reply)
}

// route handles an event locally if claimed or anyway is true, or forwards it to the active profile inbox.
func (s *Service) route(ctx context.Context, cfg *config.Config, name string, header http.Header, body []byte, anyway bool) (int, map[string]any) {
	if s.host.Claimed(cfg.Profile()) {
		return s.receive(ctx, cfg, name, header, body)
	}
	if address, ok := inboxOf(cfg); ok {
		return s.forward(ctx, "http://"+address+path(cfg.Profile(), name), header, body)
	}
	if anyway {
		return s.receive(ctx, cfg, name, header, body)
	}
	return http.StatusServiceUnavailable, map[string]any{"status": statusFailed,
		"reason": "No icebath process is running profile " + cfg.Profile() + ". Retry later."}
}

// forward posts an event to the target inbox without following redirects, returning 502 on error or redirect.
func (s *Service) forward(ctx context.Context, target string, header http.Header, body []byte) (int, map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, forwardLimit)
	defer cancel()
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "Invalid inbox address in profile directory."}
	}
	post.Header = header.Clone()
	response, err := inboxClient.Do(post)
	if err != nil {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "Profile runner did not respond. Retry the request."}
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "Profile runner returned a redirect, which the listener does not follow. Retry the request."}
	}
	reply := map[string]any{}
	json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&reply)
	return response.StatusCode, reply
}
