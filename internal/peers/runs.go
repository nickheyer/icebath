package peers

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// runsFile is the file in a profile's folder that keeps the runs this server started on peers.
const runsFile = "peer-runs.json"

// Bounds of the runs a profile keeps and of following them.
const (
	// keptRuns is the most runs a profile keeps: the oldest finished runs go first, then the oldest runs.
	keptRuns = 200
	// keptFor is how long after it started a finished run is kept.
	keptFor = 30 * 24 * time.Hour
	// followFor is how long after it started a run that has not ended is followed.
	followFor = 7 * 24 * time.Hour
	// readEvery is the shortest wait between two reads of one run's status, however fast its events come.
	readEvery = time.Second
	// readFirst and readLast bound the wait between two reads of the status of a run whose peer sends no events.
	readFirst = 2 * time.Second
	readLast  = time.Minute
)

// Kept is a run this server started on a peer, kept in the profile so every client sees it, through restarts of either side.
type Kept struct {
	// Target is the peer, or peer/profile, the run went to.
	Target string `json:"target"`
	// Text is the prompt the run was given.
	Text string `json:"text"`
	// Run is the run ID on the peer, Session the session it runs in, and Key the idempotency key it was started with.
	Run     string `json:"run"`
	Session string `json:"session,omitempty"`
	Key     string `json:"key,omitempty"`
	// Started is when the run started.
	Started time.Time `json:"started"`
	// Standing is the status last read, Read when it was read, and Problem why the last read failed, empty when it was read.
	Standing Standing  `json:"standing"`
	Read     time.Time `json:"read,omitzero"`
	Problem  string    `json:"problem,omitempty"`
}

// Finished reports whether the run has ended: completed, failed or cancelled.
func (k Kept) Finished() bool {
	return Finished(k.Standing.Status)
}

// Finished reports whether status is one a run ends in.
func Finished(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "failed", "cancelled", "canceled":
		return true
	}
	return false
}

// same reports whether k and other are the same run.
func (k Kept) same(other Kept) bool {
	return k.Target == other.Target && k.Run == other.Run
}

// runsPath returns the path of the file that keeps cfg's runs.
func runsPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), runsFile)
}

// decoded reads kept runs from data, which is empty for a profile that keeps none.
func decoded(path string, data []byte) ([]Kept, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var runs []Kept
	if err := json.Unmarshal(data, &runs); err != nil {
		return nil, errors.New("The peer runs file " + path + " cannot be read. Remove it to start a new one.")
	}
	return runs, nil
}

// kept reads the runs cfg's profile keeps, oldest first.
func kept(cfg *config.Config) ([]Kept, error) {
	path := runsPath(cfg)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decoded(path, data)
}

// pruned drops the finished runs older than keptFor, then, past keptRuns, the oldest finished runs and then the oldest runs.
func pruned(runs []Kept, now time.Time) []Kept {
	runs = slices.DeleteFunc(runs, func(k Kept) bool { return k.Finished() && now.Sub(k.Started) > keptFor })
	for len(runs) > keptRuns {
		at := slices.IndexFunc(runs, Kept.Finished)
		if at < 0 {
			at = 0
		}
		runs = slices.Delete(runs, at, at+1)
	}
	return runs
}

// change rewrites the runs cfg's profile keeps with edit under the file's lock, and tells every listener when they changed.
func (p *Peers) change(cfg *config.Config, edit func(runs []Kept) []Kept) error {
	path := runsPath(cfg)
	moved := false
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		runs, err := decoded(path, old)
		if err != nil {
			return nil, err
		}
		before, _ := json.Marshal(runs)
		runs = pruned(edit(runs), time.Now())
		after, err := json.Marshal(runs)
		if err != nil {
			return nil, err
		}
		if moved = string(before) != string(after); !moved {
			return old, nil
		}
		return json.MarshalIndent(runs, "", "  ")
	})
	if err != nil || !moved {
		return err
	}
	p.moved(cfg.Profile())
	return nil
}

// moved tells every listener that profile's kept runs changed.
func (p *Peers) moved(profile string) {
	p.runs.Lock()
	listeners := make([]func(profile string), 0, len(p.listeners))
	for _, fn := range p.listeners {
		listeners = append(listeners, fn)
	}
	p.runs.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

// Listen calls fn with the name of the profile whose kept runs changed, until stop is called. fn runs on the path that changed them,
// so it must return at once.
func (p *Peers) Listen(fn func(profile string)) (stop func()) {
	p.runs.Lock()
	defer p.runs.Unlock()
	if p.listeners == nil {
		p.listeners = map[int]func(profile string){}
	}
	p.listened++
	id := p.listened
	p.listeners[id] = fn
	return func() {
		p.runs.Lock()
		defer p.runs.Unlock()
		delete(p.listeners, id)
	}
}

// keep records run in cfg's profile and follows it until it ends.
func (p *Peers) keep(cfg *config.Config, run Kept) {
	err := p.change(cfg, func(runs []Kept) []Kept {
		at := slices.IndexFunc(runs, run.same)
		if at >= 0 {
			// A replayed run keeps the record of when it first started.
			run.Started = runs[at].Started
			runs[at] = run
			return runs
		}
		return append(runs, run)
	})
	if err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).Str("run", run.Run).Msg("Could not keep a run started on a peer")
	}
	p.follow(cfg, run)
}

// noted records what the last read of a kept run gave: its standing, or why the read failed. A run cfg's profile does not keep is left
// alone.
func (p *Peers) noted(cfg *config.Config, target, run string, standing Standing, failed error) {
	err := p.change(cfg, func(runs []Kept) []Kept {
		at := slices.IndexFunc(runs, func(k Kept) bool { return k.Target == target && k.Run == run })
		if at < 0 {
			return runs
		}
		runs[at].Read = time.Now().UTC()
		if failed != nil {
			runs[at].Problem = failed.Error()
			return runs
		}
		runs[at].Problem = ""
		runs[at].Standing = standing
		if runs[at].Session == "" {
			runs[at].Session = standing.Session
		}
		return runs
	})
	if err != nil {
		log.Debug().Err(err).Str("profile", cfg.Profile()).Str("run", run).Msg("Could not record a peer run's status")
	}
}

// Runs returns the runs cfg's profile keeps, newest first, those of target alone when it names a peer or peer/profile, and goes on
// following every one that has not ended, which a restart of this server stopped.
func (p *Peers) Runs(cfg *config.Config, target string) ([]Kept, error) {
	runs, err := kept(cfg)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		p.follow(cfg, run)
	}
	return newest(runs, target), nil
}

// newest returns runs newest first, those of target alone when it names one.
func newest(runs []Kept, target string) []Kept {
	target = strings.ToLower(strings.TrimSpace(target))
	out := slices.DeleteFunc(slices.Clone(runs), func(k Kept) bool {
		name, _, _ := strings.Cut(k.Target, "/")
		return target != "" && k.Target != target && name != target
	})
	slices.SortStableFunc(out, func(a, b Kept) int { return b.Started.Compare(a.Started) })
	return out
}

// Forget drops the run of target cfg's profile keeps, and stops following it. It reports whether the profile kept the run.
func (p *Peers) Forget(cfg *config.Config, target, run string) (bool, error) {
	run, err := runID(run)
	if err != nil {
		return false, err
	}
	resolved, err := p.Target(cfg, target)
	if err != nil {
		return false, err
	}
	forgot := false
	err = p.change(cfg, func(runs []Kept) []Kept {
		return slices.DeleteFunc(runs, func(k Kept) bool {
			gone := k.Target == resolved.String() && k.Run == run
			forgot = forgot || gone
			return gone
		})
	})
	if forgot {
		p.unfollow(cfg.Profile(), resolved.String(), run)
	}
	return forgot, err
}

// Followed reports whether this server follows the run of target in profile.
func (p *Peers) Followed(profile, target, run string) bool {
	p.runs.Lock()
	defer p.runs.Unlock()
	_, ok := p.followed[followKey(profile, target, run)]
	return ok
}

// followKey names the run of target in profile among the followed runs.
func followKey(profile, target, run string) string {
	return profile + "\x00" + target + "\x00" + run
}

// unfollow stops following the run of target in profile.
func (p *Peers) unfollow(profile, target, run string) {
	p.runs.Lock()
	stop := p.followed[followKey(profile, target, run)]
	p.runs.Unlock()
	if stop != nil {
		stop()
	}
}

// follow follows run in cfg's profile until it ends, it was started longer than followFor ago, it is forgotten, or the peers close. A
// run already followed, or one that has ended, is left alone.
func (p *Peers) follow(cfg *config.Config, run Kept) {
	if run.Finished() || time.Since(run.Started) > followFor {
		return
	}
	key := followKey(cfg.Profile(), run.Target, run.Run)
	p.runs.Lock()
	if p.closed || p.followed[key] != nil {
		p.runs.Unlock()
		return
	}
	ctx, stop := context.WithCancel(p.ctx)
	if p.followed == nil {
		p.followed = map[string]context.CancelFunc{}
	}
	p.followed[key] = stop
	p.following.Add(1)
	p.runs.Unlock()
	profiled := p.config.In(cfg.Profile())
	go func() {
		defer p.following.Done()
		defer func() {
			stop()
			p.runs.Lock()
			delete(p.followed, key)
			p.runs.Unlock()
			// A client watching the runs hears that the run is no longer followed.
			p.moved(profiled.Profile())
		}()
		p.track(ctx, profiled, run)
	}()
	p.moved(cfg.Profile())
}

// track reads the status of run whenever the peer's event stream for it moves, or on a widening schedule when the peer sends no events,
// and records each status it reads, until the run ends or ctx ends.
func (p *Peers) track(ctx context.Context, cfg *config.Config, run Kept) {
	target, err := p.Target(cfg, run.Target)
	if err != nil {
		p.noted(cfg, run.Target, run.Run, Standing{}, err)
		return
	}
	poked := make(chan struct{}, 1)
	ended := make(chan error, 1)
	streaming := false
	last := ""
	wait := readFirst
	ctx, quit := context.WithCancel(ctx)
	defer func() {
		// The event stream ends with ctx, and this waits for it, so nothing of the run is left running.
		quit()
		if streaming {
			<-ended
		}
	}()
	for ctx.Err() == nil && time.Since(run.Started) <= followFor {
		standing, err := p.standing(ctx, target, run.Run)
		if ctx.Err() != nil {
			return
		}
		p.noted(cfg, run.Target, run.Run, standing, err)
		if err == nil && Finished(standing.Status) {
			return
		}
		if !streaming {
			streaming = true
			go func() {
				ended <- target.events(ctx, "/v1/runs/"+url.PathEscape(run.Run)+"/events", &last, func() {
					select {
					case poked <- struct{}{}:
					default:
					}
				})
			}()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-poked:
			// Events come in bursts, so the status is read at most once a readEvery.
			wait = readFirst
			select {
			case <-ctx.Done():
			case <-time.After(readEvery):
			}
		case failed := <-ended:
			// The stream ended with the run, or it failed: either way the status is read now, and a stream is opened again after it.
			streaming = false
			if failed != nil {
				wait = min(wait*2, readLast)
			}
		case <-timer.C:
			wait = min(wait*2, readLast)
		}
		timer.Stop()
	}
}

// Close stops following every run and waits for the followers to end.
func (p *Peers) Close() error {
	p.runs.Lock()
	p.closed = true
	p.runs.Unlock()
	p.cancel()
	p.following.Wait()
	return nil
}
