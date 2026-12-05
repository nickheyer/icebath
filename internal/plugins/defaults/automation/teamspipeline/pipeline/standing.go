package pipeline

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How the pipeline of a profile stands
type Standing struct {
	Enabled bool
	// The app registration of Microsoft Graph and whose it is, and what it lacks
	Creds   msgraph.Credentials
	Missing string
	// Where Microsoft posts, and whether the subscriptions kept carry their secrets
	Notify    string
	Secret    bool
	Resources []string
	Deliver   string
	// The subscriptions the keeper of Microsoft Graph keeps of the meetings, the soonest to end first
	Subscriptions []msgraph.Subscription
	// Jobs by status, and the newest
	Jobs   map[string]int
	Newest *Job
	// What keeps it from working, and what may
	Problems, Warnings []string
	// The service that runs the jobs runs somewhere on this computer
	Running bool
}

// Whether the profile ever set the pipeline up
func Used(cfg *config.Config) bool {
	return cfg.GetBool(pipelineconfig.Enabled) || fsx.IsFile(statePath(cfg))
}

// How the pipeline of the profile stands, with what keeps it from working
func (p *Pipeline) Standing(cfg *config.Config) Standing {
	host := p.Graph()
	out := Standing{Enabled: cfg.GetBool(pipelineconfig.Enabled), Resources: cfg.GetStringSlice(pipelineconfig.Resources),
		Deliver: strings.TrimSpace(cfg.GetString(pipelineconfig.Deliver)), Jobs: map[string]int{}, Notify: host.Address(cfg),
		Subscriptions: p.Kept(cfg)}
	out.Secret = len(out.Subscriptions) > 0
	out.Creds, out.Missing = host.Credentials(cfg)
	if state, err := Load(cfg); err != nil {
		out.Problems = append(out.Problems, err.Error())
	} else {
		jobs := state.Sorted()
		for _, job := range jobs {
			out.Jobs[job.Status]++
		}
		if len(jobs) > 0 {
			out.Newest = jobs[0]
		}
	}
	for _, standing := range p.host.Services() {
		if standing.Name == Name && standing.Up {
			out.Running = true
		}
	}
	out.Problems, out.Warnings = append(out.Problems, p.problems(cfg, out)...), p.warnings(cfg, out)
	return out
}

// What keeps the pipeline from working, alpha's checks among them: the app, the address, what is subscribed to and Microsoft refused,
// and the places a summary goes
func (p *Pipeline) problems(cfg *config.Config, s Standing) []string {
	if !s.Enabled {
		return nil
	}
	var out []string
	if s.Missing != "" {
		out = append(out, s.Missing)
	}
	if problem := p.Graph().Unaddressed(cfg); problem != "" {
		out = append(out, problem)
	}
	if closed := p.Graph().Closed(cfg); closed != "" {
		out = append(out, closed)
	}
	if len(s.Resources) == 0 {
		out = append(out, "There are no subscriptions because Resources under Teams meetings is empty.")
	}
	refusals, _ := p.Graph().Refusals(cfg, feature+":")
	for _, refusal := range refusals {
		out = append(out, "Microsoft refused the subscription for "+refusal.Resource+": "+refusal.Problem)
	}
	if s.Deliver != "" && p.host != nil {
		if err := p.host.Check(cfg, s.Deliver); err != nil {
			out = append(out, "Summary destination is invalid: "+err.Error())
		}
	}
	return out
}

// What may keep summaries from arriving: notifications Microsoft could not deliver, no live subscription, one Microsoft lost or ended, the
// service not running, jobs failed
func (p *Pipeline) warnings(_ *config.Config, s Standing) []string {
	if !s.Enabled {
		return nil
	}
	var out []string
	live := 0
	for _, sub := range s.Subscriptions {
		if sub.Missed() {
			out = append(out, "Microsoft could not deliver some notifications for "+sub.Resource+" around "+
				sub.MissedAt.Local().Format(time.DateTime)+", so a meeting from that time may have no summary. /teams-pipeline ask summarizes "+
				"a meeting by its id or join address.")
		}
		switch {
		case sub.Status == msgraph.Missing || sub.Status == msgraph.Removed:
			out = append(out, "Microsoft no longer has the subscription "+sub.ID+". It is recreated within minutes.")
		case !sub.Expires.After(time.Now()):
			out = append(out, "The subscription "+sub.ID+" ended. It is recreated within minutes.")
		default:
			live++
		}
	}
	if live == 0 && len(out) == 0 {
		out = append(out, "No subscription is active, so Microsoft is not reporting meetings yet. One is created within minutes, or now with "+
			"/teams-pipeline maintain.")
	}
	if !s.Running {
		out = append(out, "The Teams meetings service is not running in any icebath on this computer. Start icebath server, or "+
			"start it with /services up teams-pipeline.")
	}
	if failed := s.Jobs[Failed]; failed > 0 {
		out = append(out, "Some meetings failed. /teams-pipeline jobs failed lists them, and /teams-pipeline run tries one again.")
	}
	return out
}

// How many meetings stand each way, as a user reads it: done, under way now, waiting to be tried again, failed, and waiting for their
// first run. Empty for none
func Tally(jobs map[string]int) string {
	underway := 0
	for _, status := range running {
		underway += jobs[status]
	}
	var counts []string
	for _, count := range []struct {
		n    int
		word string
	}{{jobs[Completed], "completed"}, {underway, "in progress"}, {jobs[Retrying], "retry scheduled"}, {jobs[Failed], "failed"},
		{jobs[Received], "received"}} {
		if count.n > 0 {
			counts = append(counts, strconv.Itoa(count.n)+" "+count.word)
		}
	}
	return strings.Join(counts, ", ")
}

// How the token of the app stands, fetched again first when asked
func (p *Pipeline) Token(ctx context.Context, cfg *config.Config, fresh bool) (msgraph.Health, error) {
	client, err := p.Client(cfg)
	if err != nil {
		return msgraph.Health{}, err
	}
	if fresh {
		if _, err := client.Token(ctx, true); err != nil {
			return client.Health(), err
		}
	}
	return client.Health(), nil
}

// The jobs of the profile of the status, every one for none, the most recently changed first, as many as the limit at most
func Jobs(cfg *config.Config, status string, limit int) ([]Job, error) {
	state, err := Load(cfg)
	if err != nil {
		return nil, err
	}
	var out []Job
	for _, job := range state.Sorted() {
		if status != "" && job.Status != status {
			continue
		}
		out = append(out, *job)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// The job of the id, or of a meeting id, false for none
func Find(cfg *config.Config, id string) (Job, bool) {
	state, err := Load(cfg)
	if err != nil {
		return Job{}, false
	}
	if job := state.Jobs[id]; job != nil {
		return *job, true
	}
	for _, job := range state.Sorted() {
		if job.Meeting.ID == id {
			return *job, true
		}
	}
	return Job{}, false
}
