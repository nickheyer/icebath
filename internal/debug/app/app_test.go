package app

import (
	"context"
	"reflect"
	"testing"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	debugv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/debug/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/debug/v1/debugv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type stubDebugClient struct {
	debugv1connect.DebugServiceClient
	shares int
	err    error
}

func (s *stubDebugClient) Collect(context.Context, *debugv1.CollectRequest) (*debugv1.CollectResponse, error) {
	return &debugv1.CollectResponse{Token: "tok-1"}, nil
}

func (s *stubDebugClient) Share(context.Context, *debugv1.ShareRequest) (*debugv1.ShareResponse, error) {
	s.shares++
	if s.err != nil {
		return nil, s.err
	}
	return &debugv1.ShareResponse{}, nil
}

func TestDebugShareActionIgnoresConcurrentAndClearsOnFailure(t *testing.T) {
	var kit *tui.Kit
	if _, err := tui.New(t.Context(), []tui.Screen{{
		ID: "probe",
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			"probe": func(k *tui.Kit, _ string) tea.Cmd {
				kit = k
				return nil
			},
		},
	}}, tui.Options{Settings: map[string]string{"probe": "1"}}); err != nil {
		t.Fatalf("tui.New: %v", err)
	}
	client := &stubDebugClient{err: connect.NewError(connect.CodeInternal, "paste service failed")}
	r := &report{kit: kit, service: client}
	_ = r.open()
	r.collected = &debugv1.CollectResponse{Token: "tok-1"}

	// While sharing is already set, debug.share returns nil and does not open a confirmation prompt.
	r.sharing = true
	if _, cmd := r.page.Update(wm.ActionMsg{ID: "debug.share"}); cmd != nil {
		t.Fatalf("debug.share while sharing returned non-nil cmd")
	}
	if _, cmd := r.page.Update(wm.ActionMsg{ID: "confirm.yes"}); cmd != nil {
		t.Fatalf("confirm.yes unexpectedly ran share while sharing was set")
	}
	if client.shares != 0 {
		t.Fatalf("Share calls = %d, want 0", client.shares)
	}

	// Start a real share that will fail and verify sharing is set while in-flight and cleared afterward.
	r.sharing = false
	r.page.Update(wm.ActionMsg{ID: "debug.share"})
	_, cmd := r.page.Update(wm.ActionMsg{ID: "confirm.yes"})
	if cmd == nil {
		t.Fatal("expected async command after confirming debug.share")
	}
	if !r.sharing {
		t.Fatal("r.sharing = false after starting share, want true")
	}
	if _, dup := r.page.Update(wm.ActionMsg{ID: "debug.share"}); dup != nil {
		t.Fatal("duplicate debug.share while in-flight returned non-nil cmd")
	}

	msg := cmd()
	if msg == nil {
		t.Fatal("expected apply message from share command")
	}
	fn := reflect.ValueOf(msg)
	if fn.Kind() != reflect.Func {
		t.Fatalf("expected apply function message, got %T", msg)
	}
	fn.Call(nil)

	if client.shares != 1 {
		t.Fatalf("Share calls = %d, want 1", client.shares)
	}
	if r.sharing {
		t.Fatal("r.sharing = true after failed share, want false")
	}
	if r.shared != nil {
		t.Fatalf("r.shared = %v after failed share, want nil", r.shared)
	}
}
