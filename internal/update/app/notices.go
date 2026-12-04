package app

import (
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	updatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Pause before the window follows the updates again once its stream broke, such as when its server restarts, doubled each time to the most
const (
	followPause     = time.Second
	followPauseMost = time.Minute
)

// Life of a toast that says what an update did or asks of this window
const noticeTTL = 12 * time.Second

// Tells the window what befalls the updates of icebath as it happens, for as long as the app runs: of its server's install a newer version
// found once, an update started, done, failed or settled at the new program's first start. With mine, what an update of another process
// asks of this window's own, such as that it closes once its work is done
func follow(kit *tui.Kit, service updatev1connect.UpdateServiceClient, mine bool) {
	ctx := kit.Env.Ctx
	// Versions this window was told of, each once
	told := map[string]bool{}
	go func() {
		pause := followPause
		for ctx.Err() == nil {
			stream, err := service.Watch(ctx, &updatev1.WatchRequest{Mine: mine})
			if err == nil {
				for {
					var event *updatev1.WatchResponse
					if event, err = stream.Receive(); err != nil {
						break
					}
					pause = followPause
					if text, level, ok := notice(event, told); ok {
						kit.Apply(func() tea.Cmd { return kit.WM.Toast(text, level, noticeTTL) })
					}
				}
				stream.Close()
			}
			if ctx.Err() != nil || connect.CodeOf(err) == connect.CodeUnimplemented {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, followPauseMost)
		}
	}()
}

// What the window says of an event of the updates and how, false for one it keeps quiet about, such as each step of an update
func notice(event *updatev1.WatchResponse, told map[string]bool) (string, wm.Level, bool) {
	text := event.GetText()
	switch event.GetKind() {
	case "offered":
		if told[event.GetVersion()] {
			return "", 0, false
		}
		told[event.GetVersion()] = true
		return text, wm.Info, true
	case "heard":
		return text, wm.Warn, text != ""
	case "started", "changed":
		return text, wm.Info, true
	case "done", "completed":
		return text, wm.Success, true
	case "failed":
		return text, wm.Error, true
	}
	return "", 0, false
}
