package peers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of what a run of a peer is asked, and most characters of an Idempotency-Key a run takes
const (
	maxText   = 256 << 10
	maxRunKey = 255
)

// How long a check of a peer waits for its answer
const checkWait = 15 * time.Second

// A run started at a peer and left going
type Started struct {
	Target, Session, Run, Status string
	// Idempotency-Key it was started under: the same key again gives this run
	Key      string
	Replayed bool
	// The peer keeps its replay across a restart, so the key gives the run even after the peer started again
	Durable bool
}

// How a run of a peer stands
type Standing struct {
	Target, Run, Status, Session string
	// What the run answered, once it ended, and why it failed
	Output, Error string
	// Approvals it waits on
	Waiting int
}

// What a peer told of itself as it was checked
type Health struct {
	Peer string
	// It answered, and took the key kept for it
	Reached, Keyed bool
	// Version of icebath it runs, and the profile its key is of
	Version, Profile string
	// What the features of this icebath do with a peer that it serves, and what it does not, each in words that follow can, such as
	// seat its profiles in your rooms
	Serves, Lacks []string
	// How long it took to answer
	Took time.Duration
	// Why it could not be reached or refused the key, empty when it took it
	Problem string
}

// Starts a run of the profile of a peer that answers the text, in a session made for it or in the session of the peer named, and leaves
// it going: the run, which Status and Stop follow. The same key again gives the run it started, one made when the key is empty
func (p *Peers) Run(ctx context.Context, cfg *config.Config, spec, text, key, session string) (Started, error) {
	target, err := p.Target(cfg, spec)
	if err != nil {
		return Started{}, err
	}
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return Started{}, errors.New("Write what the peer is to answer after it.")
	case len(text) > maxText:
		return Started{}, fmt.Errorf("What a run of a peer is asked has %d KiB at most.", maxText>>10)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		key = "peer-" + strs.Random(16)
	}
	if len(key) > maxRunKey || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return Started{}, fmt.Errorf("A run is started under a key of 1 to %d letters, digits or marks with no space among them.", maxRunKey)
	}
	body := map[string]any{"input": text}
	if session = strings.TrimSpace(session); session != "" {
		body["session_id"] = session
	}
	var started struct {
		Run      string `json:"run_id"`
		Status   string `json:"status"`
		Replayed bool   `json:"replayed"`
	}
	if err := target.Call(ctx, Call{Method: http.MethodPost, Path: "/v1/runs", Body: body,
		Header: map[string]string{"Idempotency-Key": key}}, &started); err != nil {
		return Started{}, err
	}
	if started.Run == "" {
		return Started{}, fmt.Errorf("The peer %s started the run but told no id of it.", target)
	}
	out := Started{Target: target.String(), Session: session, Run: started.Run, Status: strs.Filled(started.Status, "started"), Key: key,
		Replayed: started.Replayed, Durable: p.durable(ctx, target)}
	// A run in a session of its own is told the session the peer made for it
	if out.Session == "" {
		if standing, err := p.standing(ctx, target, started.Run); err == nil {
			out.Session = standing.Session
		}
	}
	return out, nil
}

// Whether the peer says it keeps the replay of a run across a restart
func (p *Peers) durable(ctx context.Context, target Target) bool {
	var told struct {
		Features struct {
			Runs struct {
				Supported bool `json:"supported"`
				Durable   bool `json:"durable"`
			} `json:"runs_idempotency"`
		} `json:"features"`
	}
	if err := target.Call(ctx, Call{Path: "/v1/capabilities", Timeout: checkWait}, &told); err != nil {
		return false
	}
	return told.Features.Runs.Supported && told.Features.Runs.Durable
}

// A run of a peer as its answer tells it
type told struct {
	Run       string           `json:"run_id"`
	Status    string           `json:"status"`
	Session   string           `json:"session_id"`
	Output    string           `json:"output"`
	Error     string           `json:"error"`
	Approvals []map[string]any `json:"approvals"`
}

// The run as Standing says it
func (t told) standing(target Target) Standing {
	return Standing{Target: target.String(), Run: t.Run, Status: t.Status, Session: t.Session, Output: t.Output, Error: t.Error,
		Waiting: len(t.Approvals)}
}

// The id of a run as typed, refused when there is none
func runID(run string) (string, error) {
	run = strings.TrimSpace(run)
	if run == "" {
		return "", errors.New("Name the run, by the id its start gave.")
	}
	return run, nil
}

// How the run of the target stands as the peer tells it
func (p *Peers) standing(ctx context.Context, target Target, run string) (Standing, error) {
	var answer told
	if err := target.Call(ctx, Call{Path: "/v1/runs/" + url.PathEscape(run)}, &answer); err != nil {
		return Standing{}, err
	}
	return answer.standing(target), nil
}

// How a run of a peer stands, with what it answered once it ended
func (p *Peers) Status(ctx context.Context, cfg *config.Config, spec, run string) (Standing, error) {
	target, err := p.Target(cfg, spec)
	if err != nil {
		return Standing{}, err
	}
	if run, err = runID(run); err != nil {
		return Standing{}, err
	}
	return p.standing(ctx, target, run)
}

// Stops a run of a peer, and tells how it stands; one that ended already is told as it ended
func (p *Peers) Stop(ctx context.Context, cfg *config.Config, spec, run string) (Standing, error) {
	target, err := p.Target(cfg, spec)
	if err != nil {
		return Standing{}, err
	}
	if run, err = runID(run); err != nil {
		return Standing{}, err
	}
	var answer told
	if err := target.Call(ctx, Call{Method: http.MethodPost, Path: "/v1/runs/" + url.PathEscape(run) + "/stop", Body: map[string]any{}},
		&answer); err != nil {
		return Standing{}, err
	}
	return answer.standing(target), nil
}

// Asks the peer what it is and whether it takes the key kept for it: its version, the profile its key is of, and whether it takes room
// members and shared rooms. A peer that can't be reached or refuses the key is told as a problem rather than failing
func (p *Peers) Check(ctx context.Context, cfg *config.Config, spec string) (Health, error) {
	target, err := p.Target(cfg, spec)
	if err != nil {
		return Health{}, err
	}
	health := Health{Peer: target.String()}
	start := time.Now()
	var told struct {
		Version   string                     `json:"version"`
		Profile   string                     `json:"profile"`
		Endpoints map[string]json.RawMessage `json:"endpoints"`
	}
	err = target.Call(ctx, Call{Path: "/v1/capabilities", Timeout: checkWait}, &told)
	health.Took = time.Since(start)
	if failure, ok := errors.AsType[*Failure](err); ok {
		health.Reached = failure.Status != 0
		health.Problem = failure.Error()
		if failure.Status == http.StatusUnauthorized {
			health.Problem = fmt.Sprintf("The peer %s does not take the key kept for it. Give it the key of its profile on the Peers screen.",
				target)
		}
		return health, nil
	}
	if err != nil {
		return Health{}, err
	}
	health.Reached, health.Keyed, health.Version, health.Profile = true, true, told.Version, told.Profile
	for route, does := range p.Routes() {
		if _, served := told.Endpoints[route]; served {
			health.Serves = append(health.Serves, does)
		} else {
			health.Lacks = append(health.Lacks, does)
		}
	}
	slices.Sort(health.Serves)
	slices.Sort(health.Lacks)
	return health, nil
}
