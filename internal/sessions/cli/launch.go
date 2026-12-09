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

// How the app is launched from the command line: on a new session, or on a session to resume or continue
type launch struct {
	resume     string
	continuing bool
	name       string
	keepCwd    bool
}

// Reads a launch of the app from the arguments: none, -r/--resume SESSION, -c/--continue [NAME], with --no-restore-cwd. false for any
// other command line
func parseLaunch(args []string) (launch, bool, error) {
	var l launch
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "-r", "--resume":
			if !inline {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return l, true, errors.New("--resume needs the id or title of a session, such as icebath -r 3f2a9c.")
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
		return l, true, errors.New("--resume and --continue can't go together. Use one of them.")
	}
	return l, true, nil
}

// Opens the app for the command line when it is a launch of it: a new session, or the session it resumes or continues. The app says on its
// way out how to come back to the sessions written to. False for any other command line
func Launch(ctx context.Context, conn *connect.Client, dir string, args []string, app App) (bool, error) {
	l, ok, err := parseLaunch(args)
	if !ok || err != nil {
		return ok, err
	}
	service := sessionsv1connect.NewSessionServiceClient(conn)
	id := ""
	// The session opens in its own folder. The folder of the process stays as it is
	switch {
	case l.resume != "":
		response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: l.resume, Tip: true})
		if err != nil {
			return true, fmt.Errorf("No session matches “%s”. Run icebath sessions list to see your sessions.", l.resume)
		}
		id = response.GetSession().GetId()
	case l.continuing:
		session, err := continued(ctx, conn, service, dir, l.name)
		if err != nil {
			return true, err
		}
		id = session.GetId()
	}
	return true, openApp(ctx, conn, app, id)
}

// Runs the app on the session, a new session when none, then prints what icebath has to tell the user that nothing showed yet
func openApp(ctx context.Context, conn *connect.Client, app App, id string) error {
	if id != "" {
		ctx = sessions.WithResume(ctx, id)
	}
	err := app(ctx, conn)
	Told(context.WithoutCancel(ctx), conn, os.Stderr)
	return err
}

// Prints what icebath has to tell the user that nothing showed yet, such as a session database it set aside, each after a warning mark.
// A server that can't be asked within a few seconds is left alone, as the command's own result already says so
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

// Whether -c of the profile continues the session this terminal showed last, as the setting is read for use: a toggle written as ${NAME}
// is the text its variable holds. On when it can't be read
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

// Session -c continues: the one titled with the name, otherwise the one this terminal showed last when it is of the profile of this run,
// otherwise the latest one of that profile made here or anywhere
func continued(ctx context.Context, conn *connect.Client, service sessionsv1connect.SessionServiceClient, dir, name string) (*sessionsv1.Session, error) {
	if name != "" {
		response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: name, Tip: true})
		if err != nil {
			return nil, fmt.Errorf("No session matches “%s”. Run icebath sessions list to see your sessions.", name)
		}
		return response.GetSession(), nil
	}
	// The breadcrumb of the terminal is of any profile run in it, and a resolve finds only a session of the profile of this run
	if crumb, ok := sessions.Remembered(dir); ok && followsTerminal(ctx, configv1connect.NewConfigServiceClient(conn), client.WindowOf(ctx).Profile()) {
		response, err := service.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: crumb.SessionID, Tip: true})
		if err == nil {
			return response.GetSession(), nil
		}
	}
	// The workspace of the launch is the git checkout the folder it works in lies in, else that folder, so a launch anywhere in a repository
	// continues the last session of that repository, and with none there the last session anywhere (upstream _resolve_last_session)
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
	return nil, errors.New("There is no session to continue. Run icebath to start a session, or icebath sessions list to see your sessions.")
}
