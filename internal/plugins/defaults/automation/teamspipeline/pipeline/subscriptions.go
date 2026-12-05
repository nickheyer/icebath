package pipeline

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Feature word the subscriptions of the pipeline are kept under by the keeper of Microsoft Graph: teams_pipeline:<resource>
const feature = "teams_pipeline"

// Owner of the subscription of a resource
func ownerOf(resource string) string { return feature + ":" + resource }

// Microsoft Graph, through which the pipeline reaches meetings and keeps its subscriptions
func (p *Pipeline) Graph() *msgraph.Graph {
	return p.graphs.Host()
}

// The Graph client of the profile's app registration, refused with what is missing
func (p *Pipeline) Client(cfg *config.Config) (*msgraph.Client, error) {
	return p.Graph().Client(cfg)
}

// The subscriptions the pipeline keeps for the profile while it is on: each resource of the meetings Microsoft tells of
func (p *Pipeline) Wants(cfg *config.Config) []msgraph.Want {
	if !cfg.GetBool(pipelineconfig.Enabled) {
		return nil
	}
	var wants []msgraph.Want
	for _, resource := range cfg.GetStringSlice(pipelineconfig.Resources) {
		if resource = strings.TrimSpace(resource); resource != "" {
			wants = append(wants, msgraph.Want{Owner: ownerOf(resource), Title: "Teams meetings", Resource: resource,
				Changes: []string{graph.ChangeFor(resource)}})
		}
	}
	return wants
}

// The subscriptions of the profile's meetings the keeper of Microsoft Graph keeps, the soonest to end first
func (p *Pipeline) Kept(cfg *config.Config) []msgraph.Subscription {
	return p.Graph().Kept(cfg, feature+":")
}

// Has Microsoft tell of the resource too: added to what the settings name, and subscribed to by the keeper now. The subscription made
func (p *Pipeline) Subscribe(ctx context.Context, cfg *config.Config, resource string) (msgraph.Subscription, error) {
	if !cfg.GetBool(pipelineconfig.Enabled) {
		return msgraph.Subscription{}, errors.New("Teams meeting summaries are off, so there are no subscriptions. Turn them on with " +
			"/teams-pipeline on.")
	}
	resource = strings.Trim(cmp.Or(strings.TrimSpace(resource), pipelineconfig.Transcripts), "/")
	resources := cfg.GetStringSlice(pipelineconfig.Resources)
	if !slices.ContainsFunc(resources, func(r string) bool { return strings.EqualFold(strings.TrimSpace(r), resource) }) {
		if err := cfg.Set(pipelineconfig.Resources, append(slices.Clone(resources), resource)); err != nil {
			return msgraph.Subscription{}, err
		}
	}
	if _, err := p.Graph().Keep(ctx, cfg, false); err != nil {
		return msgraph.Subscription{}, err
	}
	for _, s := range p.Graph().Kept(cfg, ownerOf(resource)) {
		if s.Live() {
			return s, nil
		}
	}
	if refusals, _ := p.Graph().Refusals(cfg, ownerOf(resource)); len(refusals) > 0 {
		return msgraph.Subscription{}, errors.New(strs.Full(refusals[0].Problem))
	}
	return msgraph.Subscription{}, errors.New("Microsoft did not accept the subscription for " + resource + ". /doctor msgraph shows the reason.")
}

// Extends the subscription until the time given, or as long as Graph lets its resource last
func (p *Pipeline) Renew(ctx context.Context, cfg *config.Config, id string, to time.Time) (msgraph.Subscription, error) {
	return p.Graph().Renew(ctx, cfg, id, to)
}

// Has Microsoft stop telling of what the subscription tells of: its resource no longer among those of the settings, and the subscription
// deleted at Microsoft. One Microsoft no longer has is only forgotten
func (p *Pipeline) Unsubscribe(ctx context.Context, cfg *config.Config, id string) error {
	for _, s := range p.Kept(cfg) {
		if s.ID != id {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(pipelineconfig.Resources)), func(r string) bool {
			return strings.EqualFold(strings.TrimSpace(r), s.Resource)
		})
		if err := cfg.Set(pipelineconfig.Resources, kept); err != nil {
			return err
		}
	}
	return p.Graph().Remove(ctx, cfg, id)
}

// Has the keeper look after the subscriptions of the profile now, only looking when asked to
func (p *Pipeline) Maintain(ctx context.Context, cfg *config.Config, looking bool) (msgraph.Upkeep, error) {
	return p.Graph().Keep(ctx, cfg, looking)
}

// Every subscription Microsoft Graph has of the app, those of the pipeline marked
func (p *Pipeline) Subscriptions(ctx context.Context, cfg *config.Config) ([]msgraph.Listed, error) {
	listed, err := p.Graph().Subscriptions(ctx, cfg)
	if err != nil {
		return nil, err
	}
	for i := range listed {
		listed[i].Ours = strings.HasPrefix(listed[i].Owner, feature+":")
	}
	return listed, nil
}
