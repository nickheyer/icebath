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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Request limits for remote peer runs.
const (
	maxText   = 256 << 10
	maxRunKey = 255
)

// checkWait is the timeout for peer capability and health checks
const checkWait = 15 * time.Second

// Started describes a newly started or replayed remote run.
type Started struct {
	Target, Session, Run, Status string
	// Idempotency key used to start or replay the run
	Key      string
	Replayed bool
	// Durable reports whether the peer persists idempotency keys across restarts
	Durable bool
}

// Standing describes the current status of a remote run.
type Standing struct {
	Target, Run, Status, Session string
	// Final output on completion, or error message on failure
	Output, Error string
	// Number of pending approvals
	Waiting int
}

// Health reports peer connectivity, authentication, and supported capabilities.
type Health struct {
	Peer string
	// Reached and Keyed indicate whether the server responded and accepted the API key
	Reached, Keyed bool
	// Remote icebath version and authenticated profile name
	Version, Profile string
	// Capability descriptions supported and unsupported by the peer
	Serves, Lacks []string
	// Round-trip check latency
	Took time.Duration
	// Error message when unreachable or unauthorized
	Problem string
}

// Run starts a background run on the target peer and returns immediately with its run ID.
func (p *Peers) Run(ctx context.Context, cfg *config.Config, spec, text, key, session string) (Started, error) {
	target, err := p.Target(cfg, spec)
	if err != nil {
		return Started{}, err
	}
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return Started{}, errors.New("Enter a prompt to send to the peer.")
	case len(text) > maxText:
		return Started{}, fmt.Errorf("Peer prompt cannot exceed %d KiB.", maxText>>10)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		key = "peer-" + strs.Random(16)
	}
	if len(key) > maxRunKey || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return Started{}, fmt.Errorf("Idempotency key must be 1 to %d printable ASCII characters without spaces.", maxRunKey)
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
		return Started{}, fmt.Errorf("Peer %s started the run without returning a run ID.", target)
	}
	out := Started{Target: target.String(), Session: session, Run: started.Run, Status: strs.Filled(started.Status, "started"), Key: key,
		Replayed: started.Replayed, Durable: p.durable(ctx, target)}
	// Populate the session ID assigned by the peer when none was requested.
	if out.Session == "" {
		if standing, err := p.standing(ctx, target, started.Run); err == nil {
			out.Session = standing.Session
		}
	}
	// The profile keeps the run and the server follows it, so every client, now or after a restart, sees how it goes.
	p.keep(cfg, Kept{Target: out.Target, Text: text, Run: out.Run, Session: out.Session, Key: key, Started: time.Now().UTC(),
		Standing: Standing{Target: out.Target, Run: out.Run, Status: out.Status, Session: out.Session}})
	return out, nil
}

// durable reports whether the target peer persists idempotency keys across restarts.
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

// told decodes the JSON run payload returned by a peer.
type told struct {
	Run       string           `json:"run_id"`
	Status    string           `json:"status"`
	Session   string           `json:"session_id"`
	Output    string           `json:"output"`
	Error     string           `json:"error"`
	Approvals []map[string]any `json:"approvals"`
}

// standing converts the peer response into a Standing.
func (t told) standing(target Target) Standing {
	return Standing{Target: target.String(), Run: t.Run, Status: t.Status, Session: t.Session, Output: t.Output, Error: t.Error,
		Waiting: len(t.Approvals)}
}

// runID validates and trims a non-empty run ID.
func runID(run string) (string, error) {
	run = strings.TrimSpace(run)
	if run == "" {
		return "", errors.New("Specify a run ID.")
	}
	return run, nil
}

// standing fetches the current status of run from target.
func (p *Peers) standing(ctx context.Context, target Target, run string) (Standing, error) {
	var answer told
	if err := target.Call(ctx, Call{Path: "/v1/runs/" + url.PathEscape(run)}, &answer); err != nil {
		return Standing{}, err
	}
	return answer.standing(target), nil
}

// Status fetches the current status and output of a remote run.
func (p *Peers) Status(ctx context.Context, cfg *config.Config, spec, run string) (Standing, error) {
	target, err := p.Target(cfg, spec)
	if err != nil {
		return Standing{}, err
	}
	if run, err = runID(run); err != nil {
		return Standing{}, err
	}
	standing, err := p.standing(ctx, target, run)
	if err == nil {
		p.noted(cfg, target.String(), run, standing, nil)
	}
	return standing, err
}

// Stop requests cancellation of a remote run and returns its updated status.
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
	standing := answer.standing(target)
	p.noted(cfg, target.String(), run, standing, nil)
	return standing, nil
}

// Check probes a peer's connectivity, authentication, and capability endpoints.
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
			health.Problem = fmt.Sprintf("Peer %s rejected the stored API key. Update it with /peers set %s --key <key> in your icebath "+
				"client, or in the profile's .env file as %s.", target, target.Peer.Name, KeyVariable(target.Peer.Name))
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
