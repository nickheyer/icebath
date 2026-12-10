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

// followPause and followPauseMost bound the exponential backoff when reconnecting the update stream.
const (
	followPause     = time.Second
	followPauseMost = time.Minute
)

// noticeTTL is the display duration for update notification toasts.
const noticeTTL = 12 * time.Second

// follow subscribes to update events and displays notification toasts until ctx is canceled.
func follow(kit *tui.Kit, service updatev1connect.UpdateServiceClient, mine bool) {
	ctx := kit.Env.Ctx
	// told tracks versions already toasted to avoid duplicates.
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

// notice converts an update event into a toast message and level, ignoring intermediate step events.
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
