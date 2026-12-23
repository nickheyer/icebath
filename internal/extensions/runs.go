package extensions

import (
	"context"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// currentRun serves CurrentRun: the unattended run, such as a scheduled job's run, that the icebath call the extension is answering acts
// for, read from that call's context. A call outside any run, a delegated subagent's call and a run of another profile answer not found.
func (h *Extensions) currentRun(ctx context.Context, asker Asker, _ proto.Message) (proto.Message, error) {
	cause := wire.Cause(ctx)
	if cause == nil {
		return &protocolv1.RunServed{}, nil
	}
	run, ok := runner.Executing(cause)
	if !ok || asker.Config.In(run.Profile).Profile() != asker.Config.Profile() {
		return &protocolv1.RunServed{}, nil
	}
	out := &protocolv1.RunServed{Found: true, Id: run.Run, Source: run.Source, Origin: run.Origin, Title: run.Title, Profile: run.Profile,
		Apps: run.Apps}
	if !run.Occurrence.IsZero() {
		out.Scheduled = timestamppb.New(run.Occurrence)
	}
	if !run.Started.IsZero() {
		out.Started = timestamppb.New(run.Started)
	}
	return out, nil
}
