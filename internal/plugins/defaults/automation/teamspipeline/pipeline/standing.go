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

// Standing describes the current configuration and health of a profile's Teams pipeline.
type Standing struct {
	Enabled bool
	// Microsoft Graph app credentials and any missing configuration fields.
	Creds   msgraph.Credentials
	Missing string
	// Webhook notification URL and whether stored subscriptions include client secrets.
	Notify    string
	Secret    bool
	Resources []string
	Deliver   string
	// Active or tracked Graph subscriptions, ordered soonest-to-expire first.
	Subscriptions []msgraph.Subscription
	// Job counts by status and the most recently updated job.
	Jobs   map[string]int
	Newest *Job
	// Blocking configuration errors and non-fatal operational warnings.
	Problems, Warnings []string
	// True if the Teams pipeline service is running locally.
	Running bool
}

// Used reports whether the profile has enabled the pipeline or created state on disk.
func Used(cfg *config.Config) bool {
	return cfg.GetBool(pipelineconfig.Enabled) || fsx.IsFile(statePath(cfg))
}

// Standing inspects configuration, Graph subscriptions, and persisted jobs for cfg.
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

// problems returns blocking configuration, Graph, or delivery errors.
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
		out = append(out, "No subscriptions are configured because Resources under Teams meetings is empty.")
	}
	refusals, _ := p.Graph().Refusals(cfg, feature+":")
	for _, refusal := range refusals {
		out = append(out, "Microsoft rejected the subscription for "+refusal.Resource+": "+refusal.Problem)
	}
	if s.Deliver != "" && p.host != nil {
		if err := p.host.Check(cfg, s.Deliver); err != nil {
			out = append(out, "Summary destination is invalid: "+err.Error())
		}
	}
	return out
}

// warnings returns non-fatal warnings about missed notifications, inactive subscriptions, service state, or failed jobs.
func (p *Pipeline) warnings(_ *config.Config, s Standing) []string {
	if !s.Enabled {
		return nil
	}
	var out []string
	live := 0
	for _, sub := range s.Subscriptions {
		if sub.Missed() {
			out = append(out, "Microsoft missed delivering some notifications for "+sub.Resource+" around "+
				sub.MissedAt.Local().Format(time.DateTime)+", so a meeting from that window may lack a summary. Run /teams-pipeline ask "+
				"with a meeting ID or join URL to summarize it manually.")
		}
		switch {
		case sub.Status == msgraph.Missing || sub.Status == msgraph.Removed:
			out = append(out, "Microsoft removed subscription "+sub.ID+". It will be recreated within minutes.")
		case !sub.Expires.After(time.Now()):
			out = append(out, "Subscription "+sub.ID+" expired. It will be recreated within minutes.")
		default:
			live++
		}
	}
	if live == 0 && len(out) == 0 {
		out = append(out, "No active subscription; Microsoft is not reporting meetings yet. One will be created within minutes, or run "+
			"/teams-pipeline maintain now.")
	}
	if !s.Running {
		out = append(out, "The Teams meetings service is not running locally. Start icebath server or run /services up teams-pipeline.")
	}
	if failed := s.Jobs[Failed]; failed > 0 {
		out = append(out, "Some meeting jobs failed. Run /teams-pipeline jobs failed to list them, or /teams-pipeline run <id> to retry.")
	}
	return out
}

// Tally formats job counts by status as a comma-separated summary, or "" if empty.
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

// Token returns the app's Graph token health, refreshing the token first if fresh is true.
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

// Jobs returns up to limit jobs for cfg (matching status if non-empty), ordered most recently updated first.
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

// Find looks up a job by job ID or meeting ID.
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
