package tools

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// heard counts the calls a Starter registrant hears of, by tool name.
type heard map[string]int

func (h heard) Tools() []Def { return nil }

func (h heard) Starting(_ context.Context, call *Call) { h[call.Name]++ }

// routing runs every device="user" call it is handed, the way the device bridge does once the user allows it.
type routing struct{}

func (routing) Tools() []Def { return nil }

func (routing) Route(ctx context.Context, _ *Call, _ bool, _, _ string, next func(ctx context.Context) string) string {
	return next(ctx)
}

// offering registers a fixed list of tools.
type offering []Def

func (o offering) Tools() []Def { return o }

// TestStarterHearsOfEachCallClearedToAct runs a tool that asks for nothing, one that asks for approval and reports its start twice, one
// whose approval is denied, and one that acts on the user's computer, and checks that Starter registrants hear of the first before its
// handler runs, of the second once, and of the other two never.
func TestStarterHearsOfEachCallClearedToAct(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir).In("default")
	starts := heard{}
	// What Starter registrants had heard of each call when its handler ran.
	before := map[string]int{}
	done := func(ctx context.Context, call *Call) string {
		before[call.Name] = starts[call.Name]
		return JSON(map[string]any{"success": true})
	}
	defs := offering{
		{Name: "plain", Handler: done},
		{Name: "asks", Starts: true, Handler: func(ctx context.Context, call *Call) string {
			call.Starting(ctx)
			call.Starting(ctx)
			return done(ctx, call)
		}},
		{Name: "denies", Starts: true, Handler: func(ctx context.Context, call *Call) string {
			before[call.Name] = starts[call.Name]
			return ErrorResult(errors.New("The user denied this action."))
		}},
		{Name: "remote", Device: &DeviceUse{}, Handler: done},
	}
	registry := &Registry{}
	registry.Register(starts)
	registry.Register(routing{})
	registry.Register(defs)
	for _, def := range defs {
		args := map[string]any{}
		if def.Device != nil {
			args[prompt.DeviceArgument] = prompt.DeviceUser
		}
		registry.Whole(t.Context(), def, &Call{Name: def.Name, ToolCallID: "call-" + def.Name, SessionID: "sess-1", Args: args, Env: &Env{Config: cfg}})
	}
	if starts["plain"] != 1 || before["plain"] != 1 {
		t.Errorf("plain: heard %d starts, %d before its handler ran, want 1 and 1", starts["plain"], before["plain"])
	}
	if starts["asks"] != 1 {
		t.Errorf("asks: heard %d starts, want 1", starts["asks"])
	}
	if _, ran := before["denies"]; !ran || starts["denies"] != 0 {
		t.Errorf("denies: ran %t, heard %d starts, want its handler to run and no start heard", ran, starts["denies"])
	}
	if _, ran := before["remote"]; !ran || starts["remote"] != 0 {
		t.Errorf("remote: ran %t, heard %d starts, want its handler to run on the user's computer and no start heard", ran, starts["remote"])
	}
}
