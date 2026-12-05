package doctor

import (
	"context"
	"os"
	"os/exec"
	"strings"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Whether the terminal icebath runs in shows the notifications Notifications asks for: one known to show none is said, and inside tmux
// whether tmux passes them on, which its allow-passthrough option decides and a repair turns on for the running tmux. A process with no
// terminal, such as a service, has nothing to judge: each window sends them in the form of its own terminal
func notifications(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cfg.GetString(appconfig.Notify) == tui.NotifyOff {
		return nil, nil
	}
	if os.Getenv("TERM") == "" && os.Getenv("TERM_PROGRAM") == "" {
		return nil, nil
	}
	terminal := tty.NotifierOf(os.Getenv)
	if terminal.Ignores() {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Your terminal does not show program notifications", Detail: terminal.Name,
			Fix: "Use a terminal that shows them, such as kitty, WezTerm, Ghostty, foot or iTerm2, or set Notifications off. The bell still " +
				"rings when it is turned on.", Key: "ignored"}}, nil
	}
	if terminal.Tmux {
		if kept, asked := passthrough(ctx, "notifications"); kept != nil || !asked {
			if kept == nil {
				return nil, nil
			}
			return []doctor.Finding{*kept}, nil
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Your terminal shows the notifications icebath sends", Detail: terminal.Name + ", " +
		terminal.FormName()}}, nil
}

// What the running tmux does with what icebath sends the terminal under it, which its allow-passthrough option decides: a finding when tmux
// keeps it or did not say, with a repair that turns passing on for the running tmux, nil when it passes it on. And false where no tmux can
// be asked. What names what it keeps, such as notifications
func passthrough(ctx context.Context, what string) (*doctor.Finding, bool) {
	tmux := doctor.Program("tmux")
	if tmux == "" {
		return nil, false
	}
	out, err := exec.CommandContext(ctx, tmux, "show-options", "-gv", "allow-passthrough").Output()
	if err != nil {
		return &doctor.Finding{Status: doctor.Note, Text: "tmux did not report whether it forwards " + what, Detail: doctor.Said(err),
			Key: "tmux-unread"}, true
	}
	if passing := strings.TrimSpace(string(out)); passing != "on" && passing != "all" {
		return &doctor.Finding{Status: doctor.Warn, Text: "tmux blocks " + what + " from reaching your terminal", Detail: "allow-passthrough " + passing,
			Fix: "Run tmux set -g allow-passthrough on, and add that line to your .tmux.conf so it stays.", Key: "tmux",
			Repair: func(ctx context.Context) (string, error) {
				if err := exec.CommandContext(ctx, tmux, "set-option", "-g", "allow-passthrough", "on").Run(); err != nil {
					return "", err
				}
				return "tmux now forwards " + what + " until it exits. Add set -g allow-passthrough on to your .tmux.conf to make it permanent.", nil
			}}, true
	}
	return nil, true
}
