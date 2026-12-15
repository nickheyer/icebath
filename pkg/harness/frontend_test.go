package harness

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/server"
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

type funcFrontend struct {
	run func(ctx context.Context, conn *connect.Client) error
}

func (f funcFrontend) Run(ctx context.Context, conn *connect.Client) error {
	return f.run(ctx, conn)
}

func TestAdapterTranslatesRunContextCauses(t *testing.T) {
	t.Run("kernel Rejoin cause becomes harness Rejoin", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		defer kcancel(nil)

		entered := make(chan struct{})
		var gotErr, gotCause error
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			close(entered)
			<-ctx.Done()
			gotErr = ctx.Err()
			gotCause = context.Cause(ctx)
			return nil
		}}

		done := make(chan error, 1)
		go func() {
			done <- adapt(front).Run(kctx, nil)
		}()

		<-entered
		kcancel(&kernel.Rejoin{Profile: "p"})

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("adapted Run() = %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("adapted Run did not finish after kernel context cancel")
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("frontend ctx.Err() = %v, want context.Canceled", gotErr)
		}
		rejoin, ok := gotCause.(*Rejoin)
		if !ok || rejoin.Profile != "p" {
			t.Fatalf("frontend context.Cause = %T (%v), want *harness.Rejoin{Profile: \"p\"}", gotCause, gotCause)
		}
	})

	t.Run("non-Rejoin cause passes through unchanged", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		defer kcancel(nil)

		plain := errors.New("plain stop")
		entered := make(chan struct{})
		var gotCause error
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			close(entered)
			<-ctx.Done()
			gotCause = context.Cause(ctx)
			return nil
		}}

		done := make(chan error, 1)
		go func() {
			done <- adapt(front).Run(kctx, nil)
		}()

		<-entered
		kcancel(plain)
		<-done
		if !errors.Is(gotCause, plain) {
			t.Fatalf("frontend context.Cause = %v, want %v", gotCause, plain)
		}
	})

	t.Run("already canceled kernel context is observed done immediately", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		kcancel(&kernel.Rejoin{Profile: "already"})

		var immediate bool
		var gotCause error
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			select {
			case <-ctx.Done():
				immediate = true
			default:
			}
			gotCause = context.Cause(ctx)
			return nil
		}}
		if err := adapt(front).Run(kctx, nil); err != nil {
			t.Fatalf("adapted Run() = %v, want nil", err)
		}
		if !immediate {
			t.Fatal("frontend context was not already done for pre-canceled kernel context")
		}
		rejoin, ok := gotCause.(*Rejoin)
		if !ok || rejoin.Profile != "already" {
			t.Fatalf("cause = %T (%v), want *harness.Rejoin{Profile: \"already\"}", gotCause, gotCause)
		}
	})
}

func TestAdapterTranslatesRunReturnErrorsAndCleansUpAfterFunc(t *testing.T) {
	t.Run("direct harness Rejoin becomes kernel Rejoin", func(t *testing.T) {
		front := funcFrontend{run: func(context.Context, *connect.Client) error {
			return &Rejoin{Profile: "p"}
		}}
		err := adapt(front).Run(t.Context(), nil)
		rejoin, ok := err.(*kernel.Rejoin)
		if !ok || rejoin.Profile != "p" {
			t.Fatalf("Run() = %T (%v), want *kernel.Rejoin{Profile: \"p\"}", err, err)
		}
	})

	t.Run("wrapped harness Rejoin becomes kernel Rejoin", func(t *testing.T) {
		front := funcFrontend{run: func(context.Context, *connect.Client) error {
			return fmt.Errorf("switching: %w", &Rejoin{Profile: "p"})
		}}
		err := adapt(front).Run(t.Context(), nil)
		rejoin, ok := err.(*kernel.Rejoin)
		if !ok || rejoin.Profile != "p" {
			t.Fatalf("Run() = %T (%v), want *kernel.Rejoin{Profile: \"p\"}", err, err)
		}
	})

	t.Run("kernel Rejoin passes through unchanged", func(t *testing.T) {
		want := &kernel.Rejoin{Profile: "q"}
		front := funcFrontend{run: func(context.Context, *connect.Client) error {
			return want
		}}
		err := adapt(front).Run(t.Context(), nil)
		if err != want {
			t.Fatalf("Run() = %v, want %v", err, want)
		}
	})

	t.Run("nil return stays nil and detaches kernel cancel hook", func(t *testing.T) {
		kctx, kcancel := context.WithCancelCause(t.Context())
		var frontCtx context.Context
		front := funcFrontend{run: func(ctx context.Context, _ *connect.Client) error {
			frontCtx = ctx
			return nil
		}}
		if err := adapt(front).Run(kctx, nil); err != nil {
			t.Fatalf("Run() = %v, want nil", err)
		}
		kcancel(&kernel.Rejoin{Profile: "late"})
		if cause := context.Cause(frontCtx); !errors.Is(cause, context.Canceled) {
			t.Fatalf("frontend context cause after Run returned = %v, want context.Canceled", cause)
		}
	})
}

type identifierFrontend struct {
	prog    *kernel.Program
	host    *Host
	answers bool
	label   server.Client
	hasLab  bool
}

func (f *identifierFrontend) Attach(prog *kernel.Program) { f.prog = prog }
func (f *identifierFrontend) Seat(host *Host)             { f.host = host }
func (f *identifierFrontend) ClientInfo() ClientInfo {
	return ClientInfo{Name: "My App", Version: "9.9"}
}

func (f *identifierFrontend) Run(_ context.Context, _ *connect.Client) error {
	windowID := f.host.WindowID()
	f.answers = f.prog.Server.Windows.Answers(windowID)
	f.label, f.hasLab = f.prog.Server.Windows.Label(windowID)
	return nil
}

func TestIdentifierFrontendWithNonCompliantNameStillAnswers(t *testing.T) {
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state",
		"AppData": "home/appdata", "LocalAppData": "home/localappdata",
		"ICEBATH_HOME": "icebath", "ICEBATH_MANAGED_DIR": "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv("ICEBATH_MANAGED_SYSTEM", "")
	t.Setenv("TERM", "dumb")

	front := &identifierFrontend{}
	if err := Run(t.Context(), nil, front); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}
	if !front.answers {
		t.Fatal("Server.Windows.Answers(window) = false, want true")
	}
	if !front.hasLab {
		t.Fatal("window label was not recorded")
	}
	if front.label.Name != "my-app" || front.label.Version != "9.9" {
		t.Fatalf("declared label = %+v, want Name \"my-app\" Version \"9.9\"", front.label)
	}
}
