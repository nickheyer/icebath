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

// followPause is the wait before the window follows the updates again after its stream broke, for example when the server restarts. The
// wait doubles after each retry up to followPauseMost and resets when an event arrives
const (
	followPause     = time.Second
	followPauseMost = time.Minute
)

// noticeTTL is how long a toast stays up when it reports an update result or a request from an update to this window
const noticeTTL = 12 * time.Second

// follow shows the window toasts for icebath update events while they happen, for as long as the app runs. Without mine, it follows the
// server install: each newer version that the server finds, shown once, and each update that started, finished, failed or settled at the
// first start of the new program. With mine, it follows the requests that an update in another process sends to this process, for
// example to close once its work is done
func follow(kit *tui.Kit, service updatev1connect.UpdateServiceClient, mine bool) {
	ctx := kit.Env.Ctx
	// told has the versions that this window already showed, so each version shows once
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

// notice returns the toast text and level for an update event. A newer version shows once, and a heard event shows only when it has text.
// It returns false when the window keeps quiet about the event, for example for each update step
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
