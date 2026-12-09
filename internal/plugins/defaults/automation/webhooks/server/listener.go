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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// keepEvery is how often the service renews the inboxes for the profiles this icebath runs and tries to take the listener when no
// icebath has it
const keepEvery = 5 * time.Second

// forwardLimit caps the wait for an answer when the listener passes an event to the icebath that runs its profile
const forwardLimit = 30 * time.Second

// inboxClient posts events to another icebath's inbox on this computer and never uses a proxy. It never follows a redirect, because an
// inbox answers every event itself. A redirect would send the event headers, with the sender's signature and any credential, and the
// event body to an address that neither the sender nor icebath chose
var inboxClient = &http.Client{Transport: &http.Transport{DialContext: httpx.Dial},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// listenerStatus is the report that an icebath writes in the shared config folder when it takes the listener or fails to take it: the
// address it listens at, the same address with every ${NAME} unexpanded, which the user sees, the problem when it could not listen, and
// the time of the report
type listenerStatus struct {
	Address string    `json:"address"`
	Written string    `json:"written,omitempty"`
	Problem string    `json:"problem,omitempty"`
	At      time.Time `json:"at"`
}

// inbox is the file in a profile folder with the loopback address where the icebath that runs the profile takes events from the
// listener. The file exists while that icebath runs the profile
type inbox struct {
	Address string `json:"address"`
}

// leasePath returns the lock file in the shared config folder that the icebath with the listener keeps locked
func (s *Service) leasePath() string {
	return filepath.Join(s.config.Dir(), "webhooks", "listener.lock")
}

// statusPath returns the listener report file (listenerStatus) in the shared config folder
func (s *Service) statusPath() string {
	return filepath.Join(s.config.Dir(), "webhooks", "listener.json")
}

// inboxPath returns the inbox file in the profile folder, and inboxLock returns the lock file that the icebath with that inbox keeps
// locked while the file exists
func inboxPath(cfg *config.Config) string { return filepath.Join(folder(cfg), "inbox.json") }
func inboxLock(cfg *config.Config) string { return filepath.Join(folder(cfg), "inbox.lock") }

// wanted returns the listener address from the settings, with every variable expanded
func (s *Service) wanted() string {
	return strings.TrimSpace(s.config.GetString(webhooksconfig.Address))
}

// written returns the listener address the way the settings write it, with every ${NAME} unexpanded. The user sees this text, never the
// value of a variable
func (s *Service) written() string {
	return strings.TrimSpace(cast.ToString(s.config.Written(webhooksconfig.Address)))
}

// loopback reports whether the listener address is a loopback address, so only this computer can post to the listener
func (s *Service) loopback() bool {
	host, _, err := net.SplitHostPort(s.wanted())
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

// base returns the start for every webhook address that the user sees: the public address from the settings when it is not empty,
// otherwise the listener address on this computer. Both come the way the settings write them, so no address shows the value of a variable
func (s *Service) base() string {
	if public := strings.TrimRight(strings.TrimSpace(cast.ToString(s.config.Written(webhooksconfig.Public))), "/"); public != "" {
		return public
	}
	return "http://" + reachable(s.written())
}

// reachable returns the address where this computer reaches a listener at the given address. A listener on every interface, with no
// host, 0.0.0.0 or ::, is reached through 127.0.0.1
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

// path returns the URL path for a webhook in the profile, where a service posts its events
func path(profile, name string) string {
	return "/p/" + url.PathEscape(profile) + "/webhooks/" + url.PathEscape(name)
}

// Service describes the webhooks service to the runner
func (s *Service) Service() runner.Service {
	return runner.Service{Name: "webhooks", Title: "Webhooks", About: "Receives webhook events for this icebath's profiles",
		Limit: 2 * shutdownWait, Claims: true}
}

// Start takes the listener while the settings turn the webhooks on and renews the inboxes for the profiles this icebath runs, at once and
// then every keepEvery while the webhooks are on. A settings change starts the next check at once. When the service stops, the listener
// and the inboxes close and their locks are released, so another icebath can take them over. Events that wait in groups still run when
// their groups settle
func (s *Service) Start(ctx context.Context, _ *runner.Runner) error {
	defer func() {
		if err := s.release(); err != nil {
			log.Warn().Err(err).Msg("The webhook listener did not close cleanly")
		}
	}()
	// While the webhooks are off, only a settings change starts the next check
	changed := make(chan struct{}, 1)
	stop := s.config.Follow(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		s.keep()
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

// Unready returns why the webhooks are not ready: no icebath on this computer listens at the address where services post, and the
// problem that stopped the listener. It returns an empty text once an icebath listens, and while the settings turn the webhooks off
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
	return "No icebath on this computer is listening at " + written + " yet."
}

// shutdownWait caps the time that the listener and the inbox each get to close
const shutdownWait = 5 * time.Second

// release stops the listener and the inbox, releases their locks and removes the inbox file from each profile folder
func (s *Service) release() error {
	s.mu.Lock()
	public, inboxServer, release := s.public, s.inbox, s.lease
	s.public, s.inbox, s.lease, s.inboxAddress = nil, nil, nil, ""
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
	}
	for profile, held := range boxes {
		os.Remove(inboxPath(s.config.In(profile)))
		held()
	}
	return errors.Join(errs...)
}

// Close stops the listener and the inbox, releases their locks, and drops the events that wait in groups
func (s *Service) Close() error {
	err := s.release()
	s.drop("", "icebath stopped before the group's events ran.")
	return err
}

// Stop releases the profile inbox and drops the profile events that wait in groups, before the profile folder moves or goes away. The
// inbox opens again once this icebath runs the profile again
func (s *Service) Stop(profile string) error {
	s.mu.Lock()
	if release, ok := s.boxes[profile]; ok {
		os.Remove(inboxPath(s.config.In(profile)))
		release()
		delete(s.boxes, profile)
	}
	s.mu.Unlock()
	s.drop(profile, "The profile's folder was moved or removed before the group's events ran.")
	return nil
}

// keep renews the inboxes for the profiles this icebath runs and takes the listener when no icebath has it. While the settings turn the
// webhooks off, keep releases both
func (s *Service) keep() {
	if !s.config.GetBool(webhooksconfig.Enabled) {
		if err := s.release(); err != nil {
			log.Warn().Err(err).Msg("The webhook listener did not close cleanly when the webhooks were turned off")
		}
		return
	}
	s.inboxes(s.host.Scheduled())
	s.listen()
}

// inboxes opens this icebath's inbox while it runs any profile. For each profile it runs, it takes the free inbox lock in the profile
// folder and writes the inbox address there. It releases the inbox for each profile it no longer runs
func (s *Service) inboxes(profiles []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(profiles) > 0 && s.inbox == nil {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Warn().Err(err).Msg("The inbox of webhook events could not open")
			return
		}
		server := &http.Server{Handler: s.mux(false), ReadHeaderTimeout: 10 * time.Second}
		s.inbox, s.inboxAddress = server, listener.Addr().String()
		go server.Serve(listener)
	}
	for profile, release := range s.boxes {
		if !slices.Contains(profiles, profile) {
			os.Remove(inboxPath(s.config.In(profile)))
			release()
			delete(s.boxes, profile)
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
	}
}

// inboxOf returns the inbox address from the profile folder when an icebath has the inbox lock and the address is a loopback address.
// It returns false when no icebath runs the profile events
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

// listen takes the listener when no icebath on this computer has it, and writes the listener report for the other icebath processes:
// where it listens, or why it could not listen
func (s *Service) listen() {
	s.mu.Lock()
	taken := s.public != nil
	s.mu.Unlock()
	if taken {
		return
	}
	release, free, err := fsx.TryLock(s.leasePath())
	if err != nil || !free {
		return
	}
	address, written := s.wanted(), s.written()
	// An address value that the setting can't take reads as unset, and the listener would take the default address instead. listen
	// reports the problem and does not listen
	if err := tools.Unusable(s.config, webhooksconfig.Address, webhooksconfig.Public); err != nil {
		s.say(listenerStatus{Address: address, Written: written, Problem: err.Error()})
		release()
		return
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		s.say(listenerStatus{Address: address, Written: written, Problem: fmt.Sprintf("Could not take %s: %v. Pick another address under "+
			"Webhooks in the settings.", written, httpx.Unaddressed(err))})
		release()
		return
	}
	server := &http.Server{Handler: s.mux(true), ReadHeaderTimeout: 10 * time.Second}
	s.mu.Lock()
	s.public, s.lease = server, release
	s.mu.Unlock()
	s.say(listenerStatus{Address: address, Written: written})
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		s.mu.Lock()
		if s.public == server {
			s.public, s.lease = nil, nil
			release()
		}
		s.mu.Unlock()
		s.say(listenerStatus{Address: address, Written: written, Problem: "The listener stopped: " + httpx.Unaddressed(err).Error()})
	}()
}

// say writes the listener report for every icebath on this computer, and logs the problem when the listener could not take events
func (s *Service) say(status listenerStatus) {
	status.At = time.Now()
	data, _ := json.Marshal(status)
	if err := fsx.Write(s.statusPath(), data, 0o600); err != nil {
		log.Warn().Err(err).Msg("The webhook listener status could not be saved")
	}
	if status.Problem != "" {
		log.Warn().Str("address", status.Written).Str("problem", status.Problem).Msg("The webhook listener could not take events")
	}
}

// standing returns the listener state that every icebath sees: whether an icebath listens and whether this icebath is the listener, the
// listening address, the same address the way the settings write it, and the problem while no icebath listens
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

// mux returns the routes for the public listener, which passes each event to the icebath that runs its profile, or for this icebath's
// inbox, which takes the events for the profiles this icebath runs. Only the public listener answers GET /health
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
	return mux
}

func answer(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (s *Service) handle(w http.ResponseWriter, request *http.Request, public bool) {
	profile, name := request.PathValue("profile"), request.PathValue("name")
	cfg, err := s.config.Of(profile)
	if profile == "" || err != nil {
		answer(w, http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "There is no profile " + profile + "."})
		return
	}
	limit := int64(cfg.GetInt(webhooksconfig.MaxBody))
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, limit))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			answer(w, http.StatusRequestEntityTooLarge, map[string]any{"status": statusRefused, "reason": "The event is too large."})
			return
		}
		answer(w, http.StatusBadRequest, map[string]any{"status": statusRefused, "reason": "The event could not be read."})
		return
	}
	if !public && !s.host.Claimed(profile) {
		answer(w, http.StatusServiceUnavailable, map[string]any{"status": statusFailed,
			"reason": "This icebath no longer runs the profile. Send it again."})
		return
	}
	status, reply := s.route(request.Context(), cfg, name, request.Header, body, false)
	answer(w, status, reply)
}

// route passes the event to the icebath that runs the profile events: this icebath, or the icebath with the inbox address in the profile
// folder. When no icebath runs the profile, route refuses the event, or takes it here when anyway is true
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
		"reason": "No icebath on this computer is running the profile " + cfg.Profile() + " now. Send it again later."}
}

// forward posts the event to the inbox at target and returns the status and the reply from the inbox. An inbox answers every event
// itself, so a redirect comes from something other than an icebath inbox. inboxClient never follows the redirect, and forward answers
// 502 with the reason, so the sender and Carry count the event as failed
func (s *Service) forward(ctx context.Context, target string, header http.Header, body []byte) (int, map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, forwardLimit)
	defer cancel()
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "The inbox address in the profile folder is not a valid address."}
	}
	post.Header = header.Clone()
	response, err := inboxClient.Do(post)
	if err != nil {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "The icebath that runs the profile did not answer. Send it again."}
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "The icebath that runs the profile answered with a redirect, which the listener never follows. Send it again."}
	}
	reply := map[string]any{}
	json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&reply)
	return response.StatusCode, reply
}
