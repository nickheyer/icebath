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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Word that picks the one peer that sits in calls
const Auto = "auto"

// Route a peer lists when it sits in calls, which picking a peer by itself looks for
const JoinRoute = "meet_join"

// Longest a peer takes to tell what it serves as one is picked, and to answer one verb
const (
	pickWait = 5 * time.Second
	callWait = 30 * time.Second
)

// How often a call asked of a peer is looked at for its summary, and how long it is followed at most
const (
	followEvery = 30 * time.Second
	followMost  = 7 * 24 * time.Hour
)

// Code a peer refuses with when it has no such call
const CodeNoCall = "no_call"

// What a peer is asked to join, as its API takes it
type Asked struct {
	URL  string `json:"url"`
	Mode string `json:"mode,omitempty"`
	Name string `json:"name,omitempty"`
	// Longest the call lasts in seconds, zero for the setting there, below zero for no limit
	Seconds int   `json:"duration_seconds,omitempty"`
	Headed  *bool `json:"headed,omitempty"`
	Summary *bool `json:"summary,omitempty"`
}

// What a peer answers a join, a leave or a status with
type Answer struct {
	Status Status `json:"status"`
	// Words for the user, such as that nothing there runs the bot now
	Said string `json:"said,omitempty"`
	// Summary of the call, once it was made, and the calls kept there
	Summary string   `json:"summary,omitempty"`
	Calls   []Status `json:"calls,omitempty"`
}

// The peer the words name: none for this computer, the one peer that sits in calls for auto, otherwise the peer by its name
func (m *Meet) Target(ctx context.Context, cfg *config.Config, node string) (*peers.Target, error) {
	node = strings.TrimSpace(node)
	switch strings.ToLower(node) {
	case "", "local", "here":
		return nil, nil
	case Auto:
		return m.pick(ctx, cfg)
	}
	if m.peers == nil {
		return nil, errors.New("This icebath has no peer support.")
	}
	target, err := m.peers.Target(cfg, node)
	if err != nil {
		return nil, err
	}
	return &target, nil
}

// The one peer of the profile that sits in calls, as each tells what it serves
func (m *Meet) pick(ctx context.Context, cfg *config.Config) (*peers.Target, error) {
	if m.peers == nil {
		return nil, errors.New("This icebath has no peer support.")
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
		return nil, errors.New("None of this profile's reachable peers can join Google Meet calls. Add a peer in /peers, or give a peer.")
	case 1:
		return &found[0], nil
	}
	names := make([]string, len(found))
	for i, target := range found {
		names[i] = target.String()
	}
	slices.Sort(names)
	return nil, fmt.Errorf("Several peers can join Google Meet calls: %s. Give the peer to use.", strs.And(names))
}

// Asks the peer for a call, followed here until its summary was fetched and delivered where this profile wants it
func (m *Meet) JoinThere(ctx context.Context, cfg *config.Config, target *peers.Target, joining Invite) (Answer, error) {
	asked := Asked{URL: strings.TrimSpace(joining.URL), Mode: joining.Mode, Name: joining.Name, Headed: joining.Headed, Summary: joining.Summary}
	switch {
	case joining.Duration < 0:
		asked.Seconds = -1
	case joining.Duration > 0:
		asked.Seconds = max(int(joining.Duration/time.Second), 1)
	}
	if !Allowed(asked.URL) {
		return Answer{}, errors.New("Only a Google Meet address can be joined, such as https://meet.google.com/abc-defg-hij.")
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
		return Answer{}, fmt.Errorf("The peer %s answered with no call this icebath can follow.", target)
	}
	if answer.Status.Summary {
		followed := Followed{Peer: target.String(), ID: answer.Status.ID, URL: answer.Status.URL, Session: joining.Session,
			Deliver: joining.Deliver, Asked: time.Now()}
		if err := writeJSON(followPath(cfg, followed.Peer, followed.ID), followed); err != nil {
			answer.Said = strings.TrimSpace(answer.Said + " Its summary can't be followed here: " + strs.Full(err.Error()))
		}
	}
	return answer, nil
}

// How the profile's call on the peer stands
func (m *Meet) StatusThere(ctx context.Context, target *peers.Target) (Answer, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Path: "/api/meet", Timeout: callWait}, &answer)
	return answer, err
}

// What was said in a call on the peer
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

// Has the bot on the peer say the text
func (m *Meet) SayThere(ctx context.Context, target *peers.Target, text string) (string, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/api/meet/say", Body: map[string]string{"text": text}, Timeout: callWait},
		&answer)
	return answer.Said, err
}

// Has the bot on the peer leave its call
func (m *Meet) LeaveThere(ctx context.Context, target *peers.Target) (Answer, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: "/api/meet/leave", Body: map[string]string{}, Timeout: callWait}, &answer)
	return answer, err
}

// Calls the peer keeps, newest first
func (m *Meet) CallsThere(ctx context.Context, target *peers.Target) ([]Status, error) {
	var answer Answer
	err := target.Call(ctx, peers.Call{Path: "/api/meet/calls", Timeout: callWait}, &answer)
	return answer.Calls, err
}

// A call asked of a peer, followed until its summary was delivered where the profile wants it
type Followed struct {
	Peer    string    `json:"peer"`
	ID      string    `json:"id"`
	URL     string    `json:"url"`
	Session string    `json:"session,omitempty"`
	Deliver string    `json:"deliver,omitempty"`
	Asked   time.Time `json:"asked"`
	Tried   time.Time `json:"tried,omitzero"`
	// Why the last look failed
	Problem string `json:"problem,omitempty"`
}

// Folder of the calls asked of peers
func followDir(cfg *config.Config) string { return filepath.Join(folder(cfg), "peers") }

// File of a call asked of a peer
func followPath(cfg *config.Config, peer, id string) string {
	return filepath.Join(followDir(cfg), strings.ReplaceAll(peer, "/", "~")+"--"+id+".json")
}

// The calls the profile asked of peers that are followed now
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

// Looks at each call asked of a peer that is due: once it ended and its summary was made, the summary is fetched and delivered here and
// the call no longer followed. One the peer lost or that went past a week is dropped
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

// One look at a call asked of a peer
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
	body := strings.TrimSpace(answer.Summary) + "\n\nThe bot sat in the call on the peer " + followed.Peer + "."
	m.handOut(ctx, cfg, followed.Deliver, followed.Session, titleOf(followed.URL), body, followed.ID, func(string) {})
}
