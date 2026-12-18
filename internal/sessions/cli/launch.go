package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/git"
	launching "github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// RegisterLaunch adds the session launch flags (-r/--resume, -c/--continue, --no-restore-cwd) to registry.
func RegisterLaunch(registry *launching.Registry) {
	registry.Register(launchFlags{})
}

type launchFlags struct{}

func (launchFlags) Flags() []launching.Flag {
	return []launching.Flag{
		{Names: []string{"-r", "--resume"}, Value: "session", Help: "Open the session with this id or title"},
		{Names: []string{"-c", "--continue"}, Value: "session",
			Help: "Open this terminal's last session, the newest session, or the session matching this title"},
		{Names: []string{"--no-restore-cwd"}, Help: "With -c or -r, stay in the current directory"},
	}
}

func (launchFlags) Around(ctx context.Context, _ *connect.Client, _ launching.Given, run launching.Run) error {
	return run(ctx)
}

// launch stores parsed CLI options for starting, resuming, or continuing an app session.
type launch struct {
	resume     string
	continuing bool
	name       string
	keepCwd    bool
}

// parseLaunch extracts direct app launch options from taken launch flags. It returns false when any non-launch command arguments remain.
func parseLaunch(args []string, given launching.Given) (launch, bool, error) {
	var l launch
	if len(args) > 0 {
		return l, false, nil
	}
	if given.Has("-r") {
		vals := given["-r"]
		if len(vals) == 0 || strings.TrimSpace(vals[len(vals)-1]) == "" {
			return l, true, errors.New("--resume requires a session ID or title, such as icebath -r 3f2a9c.")
		}
		l.resume = strings.TrimSpace(vals[len(vals)-1])
	}
	if given.Has("-c") {
		l.continuing = true
		if vals := given["-c"]; len(vals) > 0 {
			l.name = strings.TrimSpace(vals[len(vals)-1])
		}
	}
	if given.Has("--no-restore-cwd") {
		l.keepCwd = true
	}
	if l.resume != "" && l.continuing {
		return l, true, errors.New("--resume and --continue cannot be used together.")
	}
	return l, true, nil
}

// Launch starts the app for direct launch arguments (a new, resumed, or continued session) and prints any pending server notices afterward.
// It returns false when given any other CLI command. Once the launch arguments are accepted, and before any session is looked up, it runs
// opening.
func Launch(ctx context.Context, conn *connect.Client, dir string, args []string, given launching.Given, opening func(), app App) (bool, error) {
	l, ok, err := parseLaunch(args, given)
	if !ok || err != nil {
		return ok, err
	}
	opening()
	service := sessionsv1connect.NewSessionServiceClient(conn)
	id := ""
	// Each session opens in its own directory without modifying the caller process directory.
	switch {
	case l.resume != "":
		response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: l.resume, Tip: true})
		if err != nil {
			return true, fmt.Errorf("No session matches “%s”. Run icebath sessions list to see your sessions.", l.resume)
		}
		id = response.GetSession().GetId()
		// A kanban worker's transcript belongs to the board's dispatcher; opening it here would make an unsupervised second writer.
		if response.GetSession().GetSource() == sessions.SourceKanban {
			return true, sessions.KanbanRefusal(id)
		}
	case l.continuing:
		session, err := continued(ctx, conn, service, dir, l.name)
		if err != nil {
			return true, err
		}
		id = session.GetId()
		if session.GetSource() == sessions.SourceKanban {
			return true, sessions.KanbanRefusal(id)
		}
	}
	if l.keepCwd {
		ctx = sessions.WithKeepCwd(ctx)
	}
	return true, openApp(ctx, conn, app, id)
}

// openApp runs app on the given session ID (or a new session if empty) and prints any pending notices afterward.
func openApp(ctx context.Context, conn *connect.Client, app App, id string) error {
	if id != "" {
		ctx = sessions.WithResume(ctx, id)
	}
	err := app(ctx, conn)
	Told(context.WithoutCancel(ctx), conn, os.Stderr)
	return err
}

// Told prints pending session notices (such as a quarantined database) with a warning icon. Timeout or RPC errors are ignored.
func Told(ctx context.Context, conn *connect.Client, out io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	response, err := sessionsv1connect.NewSessionServiceClient(conn).Notices(ctx, &sessionsv1.NoticesRequest{})
	if err != nil {
		return
	}
	for _, notice := range response.GetNotices() {
		fmt.Fprintln(out, "⚠ "+notice)
	}
}

// followsTerminal reports whether -c for profile resumes the terminal's last session.
// It requests the raw resolved value so ${VAR} toggles expand, defaulting to true if unavailable.
func followsTerminal(ctx context.Context, settings configv1connect.ConfigServiceClient, profile string) bool {
	request := &configv1.ValueRequest{Profile: profile, Key: sessionsconfig.TerminalContinue, Raw: true}
	setting, err := settings.Value(ctx, request)
	if err != nil || !setting.GetFound() {
		return true
	}
	var held any
	if yaml.Unmarshal([]byte(setting.GetJson()), &held) != nil || held == nil {
		return true
	}
	return cast.ToBool(held)
}

// continued selects the session to continue with -c: named session first, then the terminal's last session in this profile, then the latest session in the workspace or anywhere.
func continued(ctx context.Context, conn *connect.Client, service sessionsv1connect.SessionServiceClient, dir, name string) (*sessionsv1.Session, error) {
	if name != "" {
		response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: name, Tip: true})
		if err != nil {
			return nil, fmt.Errorf("No session matches “%s”. Run icebath sessions list to see your sessions.", name)
		}
		return response.GetSession(), nil
	}
	// Terminal breadcrumbs span all profiles, whereas Resolve matches only sessions in the active profile.
	if crumb, ok := sessions.Remembered(dir); ok && followsTerminal(ctx, configv1connect.NewConfigServiceClient(conn), client.WindowOf(ctx).Profile()) {
		response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: crumb.SessionID, Tip: true})
		if err == nil && response.GetSession().GetSource() != sessions.SourceKanban {
			return response.GetSession(), nil
		}
	}
	// Use the git checkout root containing the launch directory as the workspace key, falling back to the directory itself and then any workspace.
	folder := launching.Folder(ctx)
	workspace := folder
	if folder != "" {
		workspace = cmp.Or(git.Root(ctx, folder, nil), folder)
	}
	for _, key := range []string{workspace, ""} {
		listed, err := service.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: 1, WorkspaceKey: key,
			ExcludeSources: []string{"cron", "subagent", "kanban"}}})
		if err != nil {
			return nil, err
		}
		if found := listed.GetSessions(); len(found) > 0 {
			response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: found[0].GetId(), Tip: true})
			if err != nil {
				return found[0], nil
			}
			return response.GetSession(), nil
		}
	}
	return nil, errors.New("No session to continue. Run icebath to start a session, or icebath sessions list to view existing sessions.")
}
