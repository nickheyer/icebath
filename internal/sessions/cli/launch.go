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

// launch stores parsed CLI options for starting, resuming, or continuing an app session.
type launch struct {
	resume     string
	continuing bool
	name       string
	keepCwd    bool
}

// parseLaunch parses direct app launch arguments: none, -r/--resume SESSION, or -c/--continue [NAME], optionally with --no-restore-cwd.
// It returns false when given any other command arguments.
func parseLaunch(args []string) (launch, bool, error) {
	var l launch
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "-r", "--resume":
			if !inline {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return l, true, errors.New("--resume requires a session ID or title, such as icebath -r 3f2a9c.")
				}
				i++
				value = args[i]
			}
			l.resume = strings.TrimSpace(value)
		case "-c", "--continue":
			l.continuing = true
			if inline {
				l.name = strings.TrimSpace(value)
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				l.name = strings.TrimSpace(args[i])
			}
		case "--no-restore-cwd":
			l.keepCwd = true
		default:
			return l, false, nil
		}
	}
	if l.resume != "" && l.continuing {
		return l, true, errors.New("--resume and --continue cannot be used together.")
	}
	return l, true, nil
}

// Launch starts the app for direct launch arguments (a new, resumed, or continued session) and prints any pending server notices afterward.
// It returns false when given any other CLI command.
func Launch(ctx context.Context, conn *connect.Client, dir string, args []string, app App) (bool, error) {
	l, ok, err := parseLaunch(args)
	if !ok || err != nil {
		return ok, err
	}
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
