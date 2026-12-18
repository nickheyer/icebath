package cli

import (
	"cmp"
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/git"
	launching "github.com/nickheyer/icebath/v2/internal/launch"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// held is a mock ConfigService returning either a literal written value or its expanded raw value.
type held struct {
	configv1connect.ConfigServiceClient
	written, used string
}

func (h held) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	if request.GetKey() != sessionsconfig.TerminalContinue {
		return &configv1.ValueResponse{}, nil
	}
	if !request.GetRaw() {
		return &configv1.ValueResponse{Found: true, Json: h.written}, nil
	}
	return &configv1.ValueResponse{Found: true, Json: h.used}, nil
}

// Verify followsTerminal uses the expanded raw setting value (such as ${NAME}).
func TestContinuingFollowsTheValueInUse(t *testing.T) {
	for _, c := range []struct {
		used string
		want bool
	}{{`"false"`, false}, {`"true"`, true}, {"false", false}, {"true", true}, {"null", true}} {
		if got := followsTerminal(t.Context(), held{written: `"${CONTINUE}"`, used: c.used}, "work"); got != c.want {
			t.Errorf("followsTerminal(%s) = %v, want %v", c.used, got, c.want)
		}
	}
}

// workspaces is a mock SessionService mapping workspace keys (or "" for any workspace) to the latest session ID and recording List filters.
type workspaces struct {
	sessionsv1connect.SessionServiceClient
	last  map[string]string
	asked []*sessionsv1.Filter
}

func (w *workspaces) List(_ context.Context, request *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	w.asked = append(w.asked, request.GetFilter())
	if id := w.last[request.GetFilter().GetWorkspaceKey()]; id != "" {
		return &sessionsv1.ListResponse{Sessions: []*sessionsv1.Session{{Id: id}}}, nil
	}
	return &sessionsv1.ListResponse{}, nil
}

func (w *workspaces) Resolve(_ context.Context, request *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	return &sessionsv1.ResolveResponse{Session: &sessionsv1.Session{Id: request.GetRef()}}, nil
}

// Verify -c without a name tries the launch workspace first and then any workspace, excluding cron, subagent, and kanban sessions in both queries.
func TestContinuingTakesTheLastSessionOfTheWorkspaceFirst(t *testing.T) {
	folder := t.TempDir()
	ctx := launching.WithFolder(t.Context(), folder)
	workspace := cmp.Or(git.Root(ctx, folder, nil), folder)
	service := &workspaces{last: map[string]string{workspace: "here", "": "anywhere"}}
	excluded := []string{"cron", "subagent", "kanban"}
	got, err := continued(ctx, nil, service, t.TempDir(), "")
	if err != nil || got.GetId() != "here" {
		t.Fatalf("continued() = (%v, %v), want session %q", got, err, "here")
	}
	if len(service.asked) != 1 || service.asked[0].GetWorkspaceKey() != workspace || service.asked[0].GetDirectory() != "" ||
		service.asked[0].GetLimit() != 1 || !slices.Equal(service.asked[0].GetExcludeSources(), excluded) {
		t.Errorf("continued() filters = %v, want workspace %q", service.asked, workspace)
	}
	service.last[workspace], service.asked = "", nil
	if got, err = continued(ctx, nil, service, t.TempDir(), ""); err != nil || got.GetId() != "anywhere" {
		t.Fatalf("continued() = (%v, %v), want fallback session %q", got, err, "anywhere")
	}
	if len(service.asked) != 2 || service.asked[1].GetWorkspaceKey() != "" || !slices.Equal(service.asked[1].GetExcludeSources(), excluded) {
		t.Errorf("continued() filters = %v, want workspace query followed by global fallback", service.asked)
	}
	service.last[""] = ""
	if got, err := continued(ctx, nil, service, t.TempDir(), ""); err == nil {
		t.Errorf("continued() with no sessions = %v, want error", got)
	}
}

type extraLaunchFlag struct{}

func (extraLaunchFlag) Flags() []launching.Flag {
	return []launching.Flag{{Names: []string{"-w", "--worktree"}, Help: "Run in a git worktree"}}
}

func (extraLaunchFlag) Around(ctx context.Context, _ *connect.Client, _ launching.Given, run launching.Run) error {
	return run(ctx)
}

func TestSessionLaunchFlagsTakeAndParse(t *testing.T) {
	var reg launching.Registry
	RegisterLaunch(&reg)
	reg.Register(extraLaunchFlag{})

	rest, given := reg.Take([]string{"-r", "Fix login, signup", "--worktree", "--no-restore-cwd"})
	if len(rest) != 0 || !given.Has("-w") {
		t.Fatalf("Take(-r ... --worktree) = (rest=%q, given=%v), want empty rest and -w", rest, given)
	}
	got, ok, err := parseLaunch(rest, given)
	if err != nil || !ok || got.resume != "Fix login, signup" || !got.keepCwd || got.continuing {
		t.Fatalf("parseLaunch(-r) = (%+v, %v, %v)", got, ok, err)
	}

	rest, given = reg.Take([]string{"--continue", "--worktree"})
	got, ok, err = parseLaunch(rest, given)
	if err != nil || !ok || !got.continuing || got.name != "" || !given.Has("-w") {
		t.Fatalf("parseLaunch(-c --worktree) = (%+v, %v, %v, given=%v)", got, ok, err, given)
	}

	rest, given = reg.Take([]string{"-r", "--worktree"})
	if _, ok, err := parseLaunch(rest, given); !ok || err == nil {
		t.Fatalf("parseLaunch(-r without value) = (ok=%v, err=%v), want error", ok, err)
	}

	rest, given = reg.Take([]string{"-r", "abc", "-c"})
	if _, ok, err := parseLaunch(rest, given); !ok || err == nil {
		t.Fatalf("parseLaunch(-r + -c) = (ok=%v, err=%v), want error", ok, err)
	}

	rest, given = reg.Take([]string{"sessions", "list"})
	if _, ok, err := parseLaunch(rest, given); ok || err != nil {
		t.Fatalf("parseLaunch(sessions list) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}
