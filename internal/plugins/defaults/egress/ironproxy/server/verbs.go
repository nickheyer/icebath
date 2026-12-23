package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
)

// Verbs runs the key proxy actions /egress offers, through the code EgressService runs for the same RPCs.
type Verbs struct {
	service *service
}

// Turned is what one key proxy turn said, in order, and how it ended.
type Turned struct {
	// Lines are the progress lines, with one line for each stand-in token the turn minted.
	Lines []*egressv1.TurnLine
	// Done is how the turn ended.
	Done *egressv1.TurnDone
}

// Turn turns key hiding on or off for cfg as request asks, running setup, rotation or a source change on the way, and collects what
// the turn said.
func (v *Verbs) Turn(ctx context.Context, cfg *config.Config, request *egressv1.TurnRequest) Turned {
	var turned Turned
	t := v.service.turn(ctx, cfg, request, func(event *egressv1.TurnEvent) error {
		switch kind := event.GetKind().(type) {
		case *egressv1.TurnEvent_Line:
			turned.Lines = append(turned.Lines, kind.Line)
		case *egressv1.TurnEvent_Minted:
			for _, m := range kind.Minted.GetMappings() {
				turned.Lines = append(turned.Lines, &egressv1.TurnLine{Text: "Stand-in token for " + m.GetEnv() + ".",
					Tone: egressv1.Tone_TONE_DETAIL})
			}
		}
		return nil
	})
	turned.Done = t.ended
	return turned
}

// Status reports the key proxy of cfg as EgressService.Status does.
func (v *Verbs) Status(ctx context.Context, cfg *config.Config) *egressv1.StatusResponse {
	return v.service.status(ctx, cfg)
}

// Start starts the key proxy of cfg once its start checks pass, answering their refusal and hint otherwise.
func (v *Verbs) Start(ctx context.Context, cfg *config.Config) (*egressv1.StartResponse, error) {
	return v.service.start(ctx, cfg)
}

// Stop stops the key proxy of cfg and reports whether one was running.
func (v *Verbs) Stop(cfg *config.Config) (bool, error) {
	return v.service.stop(context.Background(), cfg)
}

// Restart stops the key proxy of cfg and starts it again, so it reads changed API keys.
func (v *Verbs) Restart(ctx context.Context, cfg *config.Config) (*egressv1.RestartResponse, error) {
	return v.service.restart(ctx, cfg)
}

// Reload asks the running key proxy of cfg to read its rules again without dropping connections.
func (v *Verbs) Reload(ctx context.Context, cfg *config.Config) error {
	return v.service.egress.Reload(ctx, cfg)
}

// Text is the plain-text status report for the key proxy of cfg, with the stand-in tokens whole when tokens is true.
func (v *Verbs) Text(ctx context.Context, cfg *config.Config, tokens bool) string {
	return v.service.egress.Text(ctx, cfg, tokens)
}
