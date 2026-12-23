package rpcerr_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	configserver "github.com/lotekrelay/icebath/v2/internal/config/server"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
)

// crossed returns err as a client receives it: a Connect error with the same code, message and details and no Go error chain.
func crossed(t *testing.T, err error) error {
	t.Helper()
	local, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("%v holds no Connect error", err)
	}
	sent := connect.NewError(local.Code(), local.Message())
	for _, detail := range local.Details() {
		sent = sent.WithDetail(&connect.ErrorDetail{Type: detail.Type, Value: slices.Clone(detail.Value)})
	}
	return sent.WithRemote()
}

// detail packs message as an error detail.
func detail(t *testing.T, message *sessionsv1.Refusal) *connect.ErrorDetail {
	t.Helper()
	packed, err := connectproto.NewErrorDetail(message)
	if err != nil {
		t.Fatal(err)
	}
	return packed
}

// TestTheCodesAreTheServers verifies every code this package names is the code the server attaches.
func TestTheCodesAreTheServers(t *testing.T) {
	for ours, servers := range map[string]string{
		rpcerr.ConfigLocked:                      configserver.LockedRefusal,
		rpcerr.ConfigIgnored:                     configserver.IgnoredRefusal,
		rpcerr.ConfigMasked:                      configserver.MaskRefusal,
		rpcerr.ConfigPhantom:                     configserver.PhantomRefusal,
		rpcerr.ConfigUnreadable:                  configserver.UnreadableRefusal,
		rpcerr.ConfigProfileGone:                 configserver.GoneRefusal,
		rpcerr.ConfigCustom:                      configserver.CustomRefusal,
		rpcerr.ConfigConsent:                     configserver.ConsentRefusal,
		rpcerr.AgentNeedsModel:                   agentconfig.NeedsModel,
		rpcerr.AgentProviderNotConfigured:        agentconfig.ProviderNotConfigured,
		rpcerr.AgentProviderCredentialsExhausted: agentconfig.ProviderCredentialsExhausted,
		rpcerr.AgentProviderRateLimited:          agentconfig.ProviderRateLimited,
		rpcerr.AgentProviderSignIn:               agentconfig.ProviderSignIn,
	} {
		if ours != servers {
			t.Errorf("code %q, the server attaches %q", ours, servers)
		}
	}
}

// TestRefusalComesBackFromEveryForm verifies a session store refusal decodes from the server's own error, a wrapped one, one that
// crossed the wire, and one joined with another error.
func TestRefusalComesBackFromEveryForm(t *testing.T) {
	refused := fault.RefuseSession(fault.ReasonRevisionConflict, "revision", "the session moved on", "s1")
	for name, err := range map[string]error{
		"local":   refused,
		"wrapped": fmt.Errorf("send: %w", refused),
		"crossed": fmt.Errorf("call: %w", crossed(t, refused)),
		"joined":  errors.Join(errors.New("first"), crossed(t, refused)),
	} {
		got, ok := rpcerr.Refusal(err)
		if !ok || got.GetReason() != fault.ReasonRevisionConflict || got.GetField() != "revision" ||
			got.GetDetail() != "the session moved on" || got.GetSessionId() != "s1" {
			t.Errorf("%s: Refusal = %v, %v", name, got, ok)
		}
		typed, ok := rpcerr.Typed(err)
		if !ok || typed.Code != connect.CodeAborted || typed.Refusal.GetReason() != fault.ReasonRevisionConflict || typed.Import != nil ||
			typed.MCP != nil || !slices.Equal(typed.Kinds, []string{"icebath.sessions.v1.Refusal"}) || typed.Message == "" {
			t.Errorf("%s: Typed = %+v, %v", name, typed, ok)
		}
	}
}

// TestImportProblemsComeBack verifies the problems of a refused import decode once the error crossed the wire.
func TestImportProblemsComeBack(t *testing.T) {
	err := export.Check([]*sessionsv1.Transcript{{Session: &sessionsv1.Session{Id: "role", Source: "cli"},
		Messages: []*sessionsv1.Message{{Text: "x"}}}})
	got, ok := rpcerr.ImportProblems(crossed(t, err))
	if !ok || len(got.GetProblems()) != 1 || got.GetProblems()[0].GetIndex() != 0 || got.GetProblems()[0].GetSessionId() != "role" ||
		got.GetProblems()[0].GetError() == "" {
		t.Fatalf("ImportProblems = %v, %v", got, ok)
	}
	if typed, ok := rpcerr.Typed(err); !ok || typed.Code != connect.CodeInvalidArgument || len(typed.Import.GetProblems()) != 1 ||
		typed.Refusal != nil {
		t.Fatalf("Typed = %+v, %v", typed, ok)
	}
}

// TestMCPRefusalComesBack verifies the reason of a refused MCP connection operation decodes once the error crossed the wire.
func TestMCPRefusalComesBack(t *testing.T) {
	packed, err := connectproto.NewErrorDetail(&mcpv1.Refusal{Reason: "link_still_valid"})
	if err != nil {
		t.Fatal(err)
	}
	refused := connect.NewError(connect.CodeFailedPrecondition, "The sign-in link is still valid.").WithDetail(packed)
	got, ok := rpcerr.MCPRefusal(crossed(t, refused))
	if !ok || got.GetReason() != "link_still_valid" {
		t.Fatalf("MCPRefusal = %v, %v", got, ok)
	}
	if _, ok := rpcerr.Refusal(refused); ok {
		t.Fatal("an MCP refusal reads as a session store refusal")
	}
}

// TestCodeDetailsAreKinds verifies a detail that carries only its type is named by Kinds and Marked, and no message decodes from it.
func TestCodeDetailsAreKinds(t *testing.T) {
	refused := connect.NewError(connect.CodeFailedPrecondition, "Turning this on shares the server. Confirm to enable it.").
		WithDetail(&connect.ErrorDetail{Type: rpcerr.ConfigConsent})
	received := fmt.Errorf("set: %w", crossed(t, refused))
	if !rpcerr.Marked(received, rpcerr.ConfigConsent) || rpcerr.Marked(received, rpcerr.ConfigLocked) ||
		!slices.Equal(rpcerr.Kinds(received), []string{rpcerr.ConfigConsent}) {
		t.Fatalf("Kinds = %v", rpcerr.Kinds(received))
	}
	if typed, ok := rpcerr.Typed(received); !ok || typed.Refusal != nil || typed.Import != nil || typed.MCP != nil {
		t.Fatalf("Typed = %+v, %v", typed, ok)
	}
}

// TestDamagedAndForeignDetailsArePassedOver verifies a detail that does not decode, a detail of an unknown type and a code detail are
// passed over for the next detail that decodes, and that an error with no Connect error has no typed form.
func TestDamagedAndForeignDetailsArePassedOver(t *testing.T) {
	refused := connect.NewError(connect.CodeResourceExhausted, "The queue is full.").
		WithDetail(&connect.ErrorDetail{Type: "icebath.sessions.v1.Refusal", Value: []byte{0xff}}).
		WithDetail(&connect.ErrorDetail{Type: "example.v1.Unknown"}).
		WithDetail(&connect.ErrorDetail{Type: rpcerr.AgentNeedsModel}).
		WithDetail(detail(t, &sessionsv1.Refusal{Reason: fault.ReasonQueueFull}))
	if got, ok := rpcerr.Refusal(crossed(t, refused)); !ok || got.GetReason() != fault.ReasonQueueFull {
		t.Fatalf("Refusal past damaged details = %v, %v", got, ok)
	}
	if kinds := rpcerr.Kinds(refused); len(kinds) != 4 || kinds[2] != rpcerr.AgentNeedsModel {
		t.Fatalf("Kinds = %v", kinds)
	}
	for _, err := range []error{nil, errors.New("plain"), connect.NewError(connect.CodeNotFound, "No such session.")} {
		if got, ok := rpcerr.Refusal(err); ok || got != nil {
			t.Errorf("%v reads as the refusal %v", err, got)
		}
	}
	if _, ok := rpcerr.Typed(errors.New("plain")); ok {
		t.Error("a plain error has a typed form")
	}
}
