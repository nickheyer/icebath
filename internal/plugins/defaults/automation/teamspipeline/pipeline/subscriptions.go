package pipeline

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// feature is the Microsoft Graph subscription owner prefix: teams_pipeline:<resource>.
const feature = "teams_pipeline"

// ownerOf returns the Graph subscription owner key for resource.
func ownerOf(resource string) string { return feature + ":" + resource }

// Graph returns the shared Microsoft Graph service.
func (p *Pipeline) Graph() *msgraph.Graph {
	return p.graphs.Host()
}

// Client returns an authenticated Microsoft Graph client for cfg.
func (p *Pipeline) Client(cfg *config.Config) (*msgraph.Client, error) {
	return p.Graph().Client(cfg)
}

// Wants returns the Microsoft Graph subscriptions desired when the pipeline is enabled.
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

// Kept returns the profile's Teams pipeline subscriptions ordered soonest-to-expire first.
func (p *Pipeline) Kept(cfg *config.Config) []msgraph.Subscription {
	return p.Graph().Kept(cfg, feature+":")
}

// Subscribe adds resource to the profile's subscribed resources and creates the Graph subscription.
func (p *Pipeline) Subscribe(ctx context.Context, cfg *config.Config, resource string) (msgraph.Subscription, error) {
	if !cfg.GetBool(pipelineconfig.Enabled) {
		return msgraph.Subscription{}, errors.New("Teams meeting summaries are disabled, so no subscriptions are active. Enable them with " +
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
	return msgraph.Subscription{}, errors.New("Microsoft rejected the subscription for " + resource + ". Run /doctor msgraph for details.")
}

// Renew extends subscription id until to, or to the maximum lifetime allowed by Graph.
func (p *Pipeline) Renew(ctx context.Context, cfg *config.Config, id string, to time.Time) (msgraph.Subscription, error) {
	return p.Graph().Renew(ctx, cfg, id, to)
}

// Unsubscribe removes a subscription's resource from settings and deletes the subscription in Microsoft Graph.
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

// Maintain runs Graph subscription maintenance for cfg, or performs a dry run if dryRun is true.
func (p *Pipeline) Maintain(ctx context.Context, cfg *config.Config, dryRun bool) (msgraph.Upkeep, error) {
	return p.Graph().Keep(ctx, cfg, dryRun)
}

// Subscriptions lists all Microsoft Graph subscriptions for the app, marking those owned by the Teams pipeline.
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
