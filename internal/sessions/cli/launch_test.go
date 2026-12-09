package cli

import (
	"cmp"
	"context"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/git"
	launching "github.com/nickheyer/icebath/v2/internal/launch"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// Settings service that holds one value as it is written, and answers it raw as the value it comes to for use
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

// Whether -c follows the terminal reads the setting for use, a toggle written as ${NAME} the text its variable holds
func TestContinuingFollowsTheValueInUse(t *testing.T) {
	for _, c := range []struct {
		used string
		want bool
	}{{`"false"`, false}, {`"true"`, true}, {"false", false}, {"true", true}, {"null", true}} {
		if got := followsTerminal(t.Context(), held{written: `"${CONTINUE}"`, used: c.used}, "work"); got != c.want {
			t.Errorf("with %s for use, -c follows the terminal: %v", c.used, got)
		}
	}
}

// Session service that lists the last session it holds for a workspace key, the empty key for any workspace, records the filter of each
// list, and resolves a session to itself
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

// -c without a name continues the last session of the launch's workspace, the git checkout the launch folder lies in or else that folder,
// and with none there the last session anywhere, leaving out schedule, subagent and board sessions both times (upstream
// _resolve_last_session)
func TestContinuingTakesTheLastSessionOfTheWorkspaceFirst(t *testing.T) {
	folder := t.TempDir()
	ctx := launching.WithFolder(t.Context(), folder)
	workspace := cmp.Or(git.Root(ctx, folder, nil), folder)
	service := &workspaces{last: map[string]string{workspace: "here", "": "anywhere"}}
	excluded := []string{"cron", "subagent", "kanban"}
	got, err := continued(ctx, nil, service, t.TempDir(), "")
	if err != nil || got.GetId() != "here" {
		t.Fatalf("-c continues %v, %v, want the last session of the workspace", got, err)
	}
	if len(service.asked) != 1 || service.asked[0].GetWorkspaceKey() != workspace || service.asked[0].GetDirectory() != "" ||
		service.asked[0].GetLimit() != 1 || !slices.Equal(service.asked[0].GetExcludeSources(), excluded) {
		t.Errorf("-c asked for %v, want the last session of the workspace %s", service.asked, workspace)
	}
	service.last[workspace], service.asked = "", nil
	if got, err = continued(ctx, nil, service, t.TempDir(), ""); err != nil || got.GetId() != "anywhere" {
		t.Fatalf("-c continues %v, %v, want the last session anywhere", got, err)
	}
	if len(service.asked) != 2 || service.asked[1].GetWorkspaceKey() != "" || !slices.Equal(service.asked[1].GetExcludeSources(), excluded) {
		t.Errorf("-c asked for %v, want the workspace and then any workspace", service.asked)
	}
	service.last[""] = ""
	if got, err := continued(ctx, nil, service, t.TempDir(), ""); err == nil {
		t.Errorf("-c with no session anywhere continues %v", got)
	}
}
