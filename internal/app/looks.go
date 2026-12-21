package app

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// tipLife is how long the startup tip stays on screen.
const tipLife = 10 * time.Second

// profileStyles fetches and parses the custom themes in the window profile's styles folder, skipping invalid files, and returns
// them with their content tag.
func profileStyles(ctx context.Context, service appv1connect.AppServiceClient) ([]theme.Theme, string) {
	response, err := service.Skins(ctx, &appv1.SkinsRequest{})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to load profile styles")
		return nil, ""
	}
	return parseSkins(response.GetSkins()), response.GetEtag()
}

// parseSkins parses skin files into themes, logging and skipping the ones that do not parse.
func parseSkins(skins []*appv1.Skin) []theme.Theme {
	var looks []theme.Theme
	for _, style := range skins {
		look, err := theme.Parse(style.GetName(), style.GetData())
		if err != nil {
			log.Warn().Str("style", style.GetName()).Err(err).Msg("Failed to parse profile style")
			continue
		}
		looks = append(looks, look)
	}
	return looks
}

// watchStyles keeps the window's profile styles current: each time a style file of profile (the window's profile when empty) is
// added, changed or removed, the window loads the new set and wears its style again so the change shows at once. tag is the
// content tag the window already holds.
func watchStyles(kit *tui.Kit, service appv1connect.AppServiceClient, profile, tag string) context.CancelFunc {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	go func() {
		pause := attendPause
		for ctx.Err() == nil {
			stream, err := service.WatchSkins(ctx, &appv1.WatchSkinsRequest{Profile: profile, Etag: tag})
			if err == nil {
				for {
					var told *appv1.SkinsResponse
					if told, err = stream.Receive(); err != nil {
						break
					}
					pause, tag = attendPause, told.GetEtag()
					looks := parseSkins(told.GetSkins())
					kit.Apply(func() tea.Cmd {
						if ctx.Err() != nil {
							return nil
						}
						kit.Env.Styles.Replace(stylesSource, looks)
						kit.WM.Repaint()
						return kit.Wear(kit.Worn())
					})
				}
				stream.Close()
			}
			// Stop on cancellation or when the server does not stream styles.
			if ctx.Err() != nil || connect.CodeOf(err) == connect.CodeUnimplemented {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, attendPauseMost)
		}
	}()
	return cancel
}

// loadTips fetches the tips catalog off the UI loop, hands it to the window, and shows one tip when show is set.
func loadTips(kit *tui.Kit, service appv1connect.AppServiceClient, show bool) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := service.Tips(kit.Env.Ctx, &appv1.TipsRequest{Surface: "tui"})
		if err != nil {
			log.Debug().Err(err).Msg("Failed to load tips")
			return nil
		}
		return func() tea.Cmd {
			kit.Tips(response.GetTips(), response.GetPlaceholders())
			tip := kit.Tip()
			if !show || tip == "" {
				return nil
			}
			return kit.WM.Toast("Tip: "+tip, wm.Info, tipLife)
		}
	})
}

// present returns the reporter that tells the server which sessions this window shows and how long the person has been idle. The
// window itself is the attention signal, and a terminal can always ring its bell or notify.
func present(ctx context.Context, conn *connect.Client) func(report tui.Presence) {
	servers := serverv1connect.NewServerServiceClient(conn)
	return func(report tui.Presence) {
		sessions := report.Sessions
		if len(sessions) > server.PresenceSessionsMost {
			sessions = sessions[:server.PresenceSessionsMost]
		}
		_, err := servers.Activity(ctx, &serverv1.ActivityRequest{Sessions: sessions, IdleSeconds: report.Idle.Seconds(),
			Basis: server.BasisPage, CanAlert: proto.Bool(true)})
		if err != nil && ctx.Err() == nil {
			log.Debug().Err(err).Msg("Failed to report window activity")
		}
	}
}

// resumeCommand returns the command a terminal runs to reopen this window after it restarts: this executable with the profile of the
// session the window shows first (the window's profile when it shows none), resuming that session. It returns nil when a fresh shell
// would open another settings folder, because the home folder came from the environment.
func (a *App) resumeCommand(session tui.Shown) []string {
	if os.Getenv(config.HomeVariable) != "" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil || !filepath.IsAbs(exe) {
		return nil
	}
	active := cmp.Or(a.hostProfile(), a.home, a.initialProfile(), profile.Default)
	argv := []string{exe}
	if active = cmp.Or(session.Profile, active); active != "" {
		argv = append(argv, "-p", active)
	}
	// Sessions are stored when their first message is sent, so a shown session ID always names one the store can resume.
	if session.ID != "" {
		argv = append(argv, "--resume="+session.ID)
	}
	return argv
}
