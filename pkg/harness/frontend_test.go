package harness

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/kernel"
)

type stubBase struct{}

func (stubBase) Run(context.Context, *connect.Client) error { return nil }

type stubMover struct{ stubBase }

func (stubMover) Move(string) {}

type stubConsenter struct{ stubBase }

func (stubConsenter) Consent(context.Context, DeviceConsent) DeviceDecision { return DeviceDeny }

type stubBoth struct {
	stubBase
	attached bool
}

func (stubBoth) Move(string) {}

func (stubBoth) Consent(context.Context, DeviceConsent) DeviceDecision { return DeviceAllowOnce }

func (s *stubBoth) Attach(*kernel.Program) { s.attached = true }

func TestAdaptPreservesOptionalInterfaces(t *testing.T) {
	if adapt(nil) != nil {
		t.Fatal("adapt(nil) should return nil")
	}

	both := &stubBoth{}
	cases := []struct {
		name     string
		front    Frontend
		wantMove bool
		wantAsk  bool
	}{
		{"base only", stubBase{}, false, false},
		{"mover only", stubMover{}, true, false},
		{"consenter only", stubConsenter{}, false, true},
		{"mover and consenter", both, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := adapt(tc.front)
			_, gotMove := wrapped.(kernel.Mover)
			_, gotAsk := wrapped.(kernel.Consenter)
			if gotMove != tc.wantMove {
				t.Errorf("kernel.Mover = %v, want %v", gotMove, tc.wantMove)
			}
			if gotAsk != tc.wantAsk {
				t.Errorf("kernel.Consenter = %v, want %v", gotAsk, tc.wantAsk)
			}
		})
	}

	wrappedBoth := adapt(both)
	attacher, ok := wrappedBoth.(kernel.Attacher)
	if !ok {
		t.Fatal("expected adapted frontend to satisfy kernel.Attacher")
	}
	attacher.Attach(nil)
	if !both.attached {
		t.Fatal("expected Attach to forward to underlying kernel.Attacher")
	}
}
