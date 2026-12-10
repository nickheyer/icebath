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

// notifications checks whether the active terminal and tmux configuration support desktop notifications.
func notifications(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cfg.GetString(appconfig.Notify) == display.NotifyOff {
		return nil, nil
	}
	if os.Getenv("TERM") == "" && os.Getenv("TERM_PROGRAM") == "" {
		return nil, nil
	}
	terminal := tty.NotifierOf(os.Getenv)
	if terminal.Ignores() {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Terminal does not support desktop notifications", Detail: terminal.Name,
			Fix: "Use kitty, WezTerm, Ghostty, foot, or iTerm2, or disable Notifications. The terminal bell still works if enabled.", Key: "ignored"}}, nil
	}
	if terminal.Tmux {
		if kept, asked := passthrough(ctx, "notifications"); kept != nil || !asked {
			if kept == nil {
				return nil, nil
			}
			return []doctor.Finding{*kept}, nil
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Terminal supports desktop notifications", Detail: terminal.Name + ", " +
		terminal.FormName()}}, nil
}

// passthrough checks whether tmux allow-passthrough permits forwarding what to the outer terminal.
func passthrough(ctx context.Context, what string) (*doctor.Finding, bool) {
	tmux := doctor.Program("tmux")
	if tmux == "" {
		return nil, false
	}
	out, err := exec.CommandContext(ctx, tmux, "show-options", "-gv", "allow-passthrough").Output()
	if err != nil {
		return &doctor.Finding{Status: doctor.Note, Text: "Could not query tmux allow-passthrough for " + what, Detail: doctor.Said(err),
			Key: "tmux-unread"}, true
	}
	if passing := strings.TrimSpace(string(out)); passing != "on" && passing != "all" {
		return &doctor.Finding{Status: doctor.Warn, Text: "tmux blocks " + what, Detail: "allow-passthrough " + passing,
			Fix: "Run 'tmux set -g allow-passthrough on' and add it to ~/.tmux.conf.", Key: "tmux",
			Repair: func(ctx context.Context) (string, error) {
				if err := exec.CommandContext(ctx, tmux, "set-option", "-g", "allow-passthrough", "on").Run(); err != nil {
					return "", err
				}
				return "Enabled tmux allow-passthrough for this session. Add 'set -g allow-passthrough on' to ~/.tmux.conf to persist.", nil
			}}, true
	}
	return nil, true
}
