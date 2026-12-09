package doctor

import (
	"context"
	"os"
	"os/exec"
	"strings"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// Checks whether the terminal icebath runs in shows the notifications the Notifications setting turns on. A terminal that is known
// not to show notifications is reported. Inside tmux the check also covers whether tmux passes them on, which its allow-passthrough option
// decides, and a repair turns that option on for the running tmux. A process with no terminal, for example a service, is not checked: each
// window sends notifications in the form its own terminal takes
func notifications(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cfg.GetString(appconfig.Notify) == display.NotifyOff {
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

// Reports how the running tmux treats the sequences icebath sends to the terminal under it, which its allow-passthrough option decides.
// It returns a finding when tmux keeps them or did not answer, with a repair that turns passing on for the running tmux, and nil when
// tmux passes them on. The second result is false when no tmux can be asked. The what argument is the thing tmux keeps, for example
// notifications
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
