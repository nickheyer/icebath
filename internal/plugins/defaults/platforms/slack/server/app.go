package server

import (
	"context"
	"encoding/json"

	"connectrpc.com/connect/v2"

	slackgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/gateway"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	slackv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/slack/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// experienceOf returns the manifest's experience for the wire experience, and whether the wire value is known.
func experienceOf(wire slackv1.Experience) (slackgateway.Experience, bool) {
	switch wire {
	case slackv1.Experience_EXPERIENCE_ASSISTANT_UNSPECIFIED:
		return slackgateway.Assistant, true
	case slackv1.Experience_EXPERIENCE_AGENT:
		return slackgateway.Agent, true
	case slackv1.Experience_EXPERIENCE_NONE:
		return slackgateway.Plain, true
	}
	return "", false
}

// App returns the complete Slack app manifest for the profile, saved as slack-manifest.json in the profile folder when asked.
func (s *service) App(ctx context.Context, request *slackv1.AppRequest) (*slackv1.AppResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	experience, ok := experienceOf(request.GetExperience())
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The messaging experience is not known. Use assistant, agent or none.")
	}
	if err := slackgateway.CheckLong(request.GetLongDescription()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	manifest, err := slackgateway.AppFor(ctx, cfg, s.apps, slackgateway.AppAsk{Name: request.GetName(), About: request.GetDescription(),
		Long: request.GetLongDescription(), Experience: experience, Address: request.GetRequestUrl()})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	written, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "Could not write the Slack manifest. Try again.")
	}
	written = append(written, '\n')
	out := &slackv1.AppResponse{ManifestJson: string(written), LeftOut: manifest.Left}
	for _, entry := range manifest.Features.Slashes {
		out.Commands = append(out.Commands, &slackv1.SlashCommand{Name: entry.Command[1:], Description: entry.Description,
			Usage: entry.Usage})
	}
	if request.GetSave() {
		if !cfg.Exists(cfg.Profile()) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "The profile folder is gone, so the manifest was not saved.")
		}
		out.Path = slackgateway.AppPath(cfg)
		if err := fsx.Write(out.Path, written, 0o600); err != nil {
			return nil, connect.NewError(connect.CodeInternal, "Could not save the Slack manifest. "+strs.Full(err.Error()))
		}
	}
	out.Steps = slackgateway.AppSteps(out.Path)
	return out, nil
}
