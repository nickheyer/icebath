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

// How often an icebath that does not listen looks to take the listener over, and keeps the inboxes of the profiles it runs
const keepEvery = 5 * time.Second

// Longest an event handed to the icebath that runs its profile takes to be answered
const forwardLimit = 30 * time.Second

// Client that hands events to the inbox of another icebath of this computer, never through a proxy
var inboxClient = &http.Client{Transport: &http.Transport{DialContext: httpx.Dial}}

// What the icebath that took the listener, or failed to, says of it in the shared config folder: the address it listens at, and that
// address as the settings write it, every ${NAME} kept, which is what a person is told
type listenerStatus struct {
	Address string    `json:"address"`
	Written string    `json:"written,omitempty"`
	Problem string    `json:"problem,omitempty"`
	At      time.Time `json:"at"`
}

// Where the icebath that runs a profile takes the events the listener hands it, kept in the profile's folder while it does
type inbox struct {
	Address string `json:"address"`
}

// File in the shared config folder of the lock the icebath that holds the one listener of this computer keeps
func (s *Service) leasePath() string {
	return filepath.Join(s.config.Dir(), "webhooks", "listener.lock")
}

// File in the shared config folder of what the icebath that took the listener, or failed to, says of it
func (s *Service) statusPath() string {
	return filepath.Join(s.config.Dir(), "webhooks", "listener.json")
}

// Files in the profile's folder of the inbox of the icebath that runs its events: where it is, and the lock it holds while it is there
func inboxPath(cfg *config.Config) string { return filepath.Join(folder(cfg), "inbox.json") }
func inboxLock(cfg *config.Config) string { return filepath.Join(folder(cfg), "inbox.lock") }

// Address the listener takes as the settings say
func (s *Service) wanted() string {
	return strings.TrimSpace(s.config.GetString(webhooksconfig.Address))
}

// Address the listener takes as the settings write it, every ${NAME} kept: what a person is told of it
func (s *Service) written() string {
	return strings.TrimSpace(cast.ToString(s.config.Written(webhooksconfig.Address)))
}

// Whether the listener takes events from this computer alone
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

// Start of every webhook's address as a person is shown it: the public address set, else this computer's, each as the settings write it
// so that no address shows the value of a variable it names
func (s *Service) base() string {
	if public := strings.TrimRight(strings.TrimSpace(cast.ToString(s.config.Written(webhooksconfig.Public))), "/"); public != "" {
		return public
	}
	return "http://" + reachable(s.written())
}

// The address a listener takes as this computer reaches it: every address of it through 127.0.0.1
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

// Path a service posts the webhook's events to
func path(profile, name string) string {
	return "/p/" + url.PathEscape(profile) + "/webhooks/" + url.PathEscape(name)
}

// The webhooks as a service of this icebath
func (s *Service) Service() runner.Service {
	return runner.Service{Name: "webhooks", Title: "Webhooks", About: "Takes the events services post to the webhooks of the profiles this icebath runs",
		Limit: 2 * shutdownWait, Claims: true}
}

// Takes the listener while the settings turn it on and keeps the inboxes of the profiles this icebath runs, now and every little while
// after while the service runs; as it stops both close and their locks are let go, so another icebath takes them up. Events waiting in
// groups go on and run as their groups settle
func (s *Service) Start(ctx context.Context, _ *runner.Runner) error {
	defer func() {
		if err := s.release(); err != nil {
			log.Warn().Err(err).Msg("The webhook listener did not close cleanly")
		}
	}()
	// While the webhooks are off, only a settings change starts the next look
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

// Why the webhooks are not ready: no icebath of this computer listens where services post to, with why; empty once one does, and while
// the settings turn the webhooks off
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
	return "No icebath of this computer listens at " + written + " yet."
}

// Longest the listener and the inbox each take to close
const shutdownWait = 5 * time.Second

// Stops the listener and the inbox and lets go of their locks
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

// Stops the listener and the inbox, lets go of their locks and of the events waiting in groups
func (s *Service) Close() error {
	err := s.release()
	s.drop("", "icebath stopped before the events of the group ran.")
	return err
}

// Lets go of the inbox of the profile and of its events waiting in groups before its folder moves or goes; the inbox opens again once this
// icebath runs the profile again
func (s *Service) Stop(profile string) error {
	s.mu.Lock()
	if release, ok := s.boxes[profile]; ok {
		os.Remove(inboxPath(s.config.In(profile)))
		release()
		delete(s.boxes, profile)
	}
	s.mu.Unlock()
	s.drop(profile, "The profile's folder moved or went before the events of the group ran.")
	return nil
}

// Keeps the inboxes of the profiles this icebath runs, and takes the listener when no icebath holds it; lets go of both while the settings
// turn the webhooks off
func (s *Service) keep() {
	if !s.config.GetBool(webhooksconfig.Enabled) {
		if err := s.release(); err != nil {
			log.Warn().Err(err).Msg("The webhook listener did not close cleanly as the webhooks were turned off")
		}
		return
	}
	s.inboxes(s.host.Scheduled())
	s.listen()
}

// Opens this icebath's inbox while it runs profiles, tells each profile it runs where it is, and lets go of those it no longer runs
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

// Where the icebath that runs the profile's events takes them, false when none does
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

// Takes the listener when no icebath of this computer holds it, telling the others where it listens or why it could not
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
	// An address the settings can't take would listen at the default in its place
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

// Tells every icebath how the listener stands
func (s *Service) say(status listenerStatus) {
	status.At = time.Now()
	data, _ := json.Marshal(status)
	if err := fsx.Write(s.statusPath(), data, 0o600); err != nil {
		log.Warn().Err(err).Msg("How the webhook listener stands could not be kept")
	}
	if status.Problem != "" {
		log.Warn().Str("address", status.Written).Str("problem", status.Problem).Msg("The webhook listener could not take events")
	}
}

// How the listener stands as every icebath sees it: whether one listens and it is this one, where it listens and that address as the
// settings write it, and why it could not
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

// Routes of the listener services post to, which hands each event to the icebath that runs its profile, or of this icebath's inbox,
// which takes the events of the profiles it runs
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

// Hands the event to the icebath that runs the profile's events: this one, or the one whose inbox the profile names; when none does, it
// is refused, or taken here when asked to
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
		"reason": "No icebath of this computer runs the profile " + cfg.Profile() + " now. Send it again later."}
}

// Posts the event to the address and answers what it answered
func (s *Service) forward(ctx context.Context, target string, header http.Header, body []byte) (int, map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, forwardLimit)
	defer cancel()
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return http.StatusBadGateway, map[string]any{"status": statusFailed, "reason": err.Error()}
	}
	post.Header = header.Clone()
	response, err := inboxClient.Do(post)
	if err != nil {
		return http.StatusBadGateway, map[string]any{"status": statusFailed,
			"reason": "The icebath that runs the profile did not answer. Send it again."}
	}
	defer response.Body.Close()
	reply := map[string]any{}
	json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&reply)
	return response.StatusCode, reply
}
