package meet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Auto selects the sole peer capable of joining Meet calls.
const Auto = "auto"

// JoinRoute is the capability endpoint advertised by peers that can join calls.
const JoinRoute = "meet_join"

// Timeouts for peer capability discovery and RPC calls.
const (
	pickWait = 5 * time.Second
	callWait = 30 * time.Second
)

// Polling interval and maximum tracking duration for peer call summaries.
const (
	followEvery = 30 * time.Second
	followMost  = 7 * 24 * time.Hour
)

// CodeNoCall is returned by a peer when the requested call ID does not exist.
const CodeNoCall = "no_call"

// Asked is the peer API request payload for joining a call.
type Asked struct {
	URL  string `json:"url"`
	Mode string `json:"mode,omitempty"`
	Name string `json:"name,omitempty"`
	// Duration limit in seconds: zero uses the peer's default, and negative disables the limit.
	Seconds int   `json:"duration_seconds,omitempty"`
	Headed  *bool `json:"headed,omitempty"`
	Summary *bool `json:"summary,omitempty"`
}

// Answer is the peer API response for call actions and queries.
type Answer struct {
	Status Status `json:"status"`
	// Informational message for the user.
	Said string `json:"said,omitempty"`
	// Generated call summary and saved call list.
	Summary string   `json:"summary,omitempty"`
	Calls   []Status `json:"calls,omitempty"`
}

// Target resolves node to a peer target, returning nil for local execution.
func (m *Meet) Target(ctx context.Context, cfg *config.Config, node string) (*peers.Target, error) {
	node = strings.TrimSpace(node)
	switch strings.ToLower(node) {
	case "", "local", "here":
		return nil, nil
	case Auto:
		return m.pick(ctx, cfg)
	}
	if m.peers == nil {
		return nil, errors.New("Peer support is disabled in this instance.")
	}
	target, err := m.peers.Target(cfg, node)
	if err != nil {
		return nil, err
	}
	return &target, nil
}

// Selects the single reachable peer that advertises JoinRoute.
func (m *Meet) pick(ctx context.Context, cfg *config.Config) (*peers.Target, error) {
	if m.peers == nil {
		return nil, errors.New("Peer support is disabled in this instance.")
	}
	list, err := m.peers.List(cfg)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var found []peers.Target
	var wait sync.WaitGroup
	for _, peer := range list {
		target, err := m.peers.Target(cfg, peer.Name)
		if err != nil {
			continue
		}
		wait.Go(func() {
			var told struct {
				Endpoints map[string]any `json:"endpoints"`
			}
			if target.Call(ctx, peers.Call{Path: "/v1/capabilities", Timeout: pickWait}, &told) != nil {
				return
			}
			if _, serves := told.Endpoints[JoinRoute]; serves {
				mu.Lock()
				found = append(found, target)
				mu.Unlock()
			}
		})
	}
	wait.Wait()
	switch len(found) {
	case 0:
		return nil, errors.New("No reachable peer supports Google Meet calls. Add a peer in /peers or specify a peer name.")
	case 1:
		return &found[0], nil
	}
	names := make([]string, len(found))
	for i, target := range found {
		names[i] = target.String()
	}
	slices.Sort(names)
	return nil, fmt.Errorf("Multiple peers support Google Meet calls: %s. Specify which peer to use.", strs.And(names))
}

// JoinThere starts a call on a peer and tracks it locally for summary delivery.
func (m *Meet) JoinThere(ctx context.Context, cfg *config.Config, target *peers.Target, joining Invite) (Answer, error) {
	asked := Asked{URL: strings.TrimSpace(joining.URL), Mode: joining.Mode, Name: joining.Name, Headed: joining.Headed, Summary: joining.Summary}
	switch {
	case joining.Duration < 0:
		asked.Seconds = -1
	case joining.Duration > 0:
		asked.Seconds = max(int(joining.Duration/time.Second), 1)
	}
	if !Allowed(asked.URL) {
		return Answer{}, errors.New("Only Google Meet URLs are supported, such as https://meet.google.com/abc-defg-hij.")
	}
	if joining.Deliver != "" {
		if err := m.host.Check(cfg, joining.Deliver); err != nil {
			return Answer{}, err
		}
	}
	var answer Answer
	if err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/api/meet/join", Body: asked, Timeout: callWait}, &answer); err != nil {
		return Answer{}, err
	}
	if !ValidID(answer.Status.ID) {
		return Answer{}, fmt.Errorf("Peer %s returned an invalid call ID.", target)
	}
	if answer.Status.Summary {
		followed := Followed{Peer: target.String(), ID: answer.Status.ID, URL: answer.Status.URL, Session: joining.Session,
			Deliver: joining.Deliver, Asked: time.Now()}
		if err := writeJSON(followPath(cfg, followed.Peer, followed.ID), followed); err != nil {
			answer.Said = strings.TrimSpace(answer.Said + " Could not track summary locally: " + strs.Full(err.Error()))
		}
	}
	return answer, nil
}

// StatusThere fetches the current or last call status from a peer.
func (m *Meet) StatusThere(ctx context.Context, target *peers.Target) (Answer, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Path: "/api/meet", Timeout: callWait}, &answer)
	return answer, err
}

// TranscriptThere fetches a call transcript from a peer.
func (m *Meet) TranscriptThere(ctx context.Context, target *peers.Target, id string, last int) (Transcript, error) {
	query := url.Values{}
	if id != "" {
		query.Set("id", id)
	}
	if last > 0 {
		query.Set("last", strconv.Itoa(last))
	}
	path := "/api/meet/transcript"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var out Transcript
	err := target.Call(ctx, peers.Call{Path: path, Timeout: callWait}, &out)
	return out, err
}

// SayThere queues speech text on a peer's active call.
func (m *Meet) SayThere(ctx context.Context, target *peers.Target, text string) (string, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/api/meet/say", Body: map[string]string{"text": text}, Timeout: callWait},
		&answer)
	return answer.Said, err
}

// LeaveThere requests the bot on a peer to leave its call.
func (m *Meet) LeaveThere(ctx context.Context, target *peers.Target) (Answer, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/api/meet/leave", Body: map[string]string{}, Timeout: callWait}, &answer)
	return answer, err
}

// CallsThere lists saved calls on a peer, newest first.
func (m *Meet) CallsThere(ctx context.Context, target *peers.Target) ([]Status, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Path: "/api/meet/calls", Timeout: callWait}, &answer)
	return answer.Calls, err
}

// Followed tracks a peer-hosted call awaiting summary retrieval.
type Followed struct {
	Peer    string    `json:"peer"`
	ID      string    `json:"id"`
	URL     string    `json:"url"`
	Session string    `json:"session,omitempty"`
	Deliver string    `json:"deliver,omitempty"`
	Asked   time.Time `json:"asked"`
	Tried   time.Time `json:"tried,omitzero"`
	// Most recent polling error, if any.
	Problem string `json:"problem,omitempty"`
}

// Returns the directory storing tracked peer call files.
func followDir(cfg *config.Config) string { return filepath.Join(folder(cfg), "peers") }

// Returns the tracking file path for a peer call.
func followPath(cfg *config.Config, peer, id string) string {
	return filepath.Join(followDir(cfg), strings.ReplaceAll(peer, "/", "~")+"--"+id+".json")
}

// Following returns all peer calls currently tracked for summary delivery.
func (m *Meet) Following(cfg *config.Config) []Followed {
	entries, err := os.ReadDir(followDir(cfg))
	if err != nil {
		return nil
	}
	var out []Followed
	for _, entry := range entries {
		var followed Followed
		if strings.HasSuffix(entry.Name(), ".json") && readJSON(filepath.Join(followDir(cfg), entry.Name()), &followed) && followed.ID != "" {
			out = append(out, followed)
		}
	}
	return out
}

// Polls due peer calls for finished summaries and delivers them locally, expiring missing or week-old entries.
func (m *Meet) follow(ctx context.Context, cfg *config.Config) {
	for _, followed := range m.Following(cfg) {
		path := followPath(cfg, followed.Peer, followed.ID)
		if time.Since(followed.Asked) > followMost {
			os.Remove(path)
			continue
		}
		if time.Since(followed.Tried) < followEvery {
			continue
		}
		release, free, err := fsx.TryLock(path + ".lock")
		if err != nil || !free {
			continue
		}
		m.work.Go(func() {
			defer release()
			m.look(ctx, cfg, followed, path)
		})
	}
}

// Checks a single tracked peer call and delivers its summary if ready.
func (m *Meet) look(ctx context.Context, cfg *config.Config, followed Followed, path string) {
	followed.Tried, followed.Problem = time.Now(), ""
	target, err := m.Target(ctx, cfg, followed.Peer)
	var answer Answer
	if err == nil {
		err = target.Call(ctx, peers.Call{Path: "/api/meet/calls/" + url.PathEscape(followed.ID), Timeout: callWait}, &answer)
	}
	if failure, ok := errors.AsType[*peers.Failure](err); ok && failure.Code == CodeNoCall {
		os.Remove(path)
		return
	}
	if err != nil {
		followed.Problem = strs.Full(err.Error())
		writeJSON(path, followed)
		return
	}
	st := answer.Status
	if st.State != Left || st.SummaryOwed {
		writeJSON(path, followed)
		return
	}
	os.Remove(path)
	if strings.TrimSpace(answer.Summary) == "" {
		return
	}
	body := strings.TrimSpace(answer.Summary) + "\n\nCall hosted on peer " + followed.Peer + "."
	m.handOut(ctx, cfg, followed.Deliver, followed.Session, titleOf(followed.URL), body, followed.ID, func(string) {})
}
