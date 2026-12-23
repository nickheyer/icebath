package approvals

import (
	"cmp"
	"strings"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Defaults of the approval suggestions: the days of history read, the approvals a command needs before it is proposed, and the
// proposals given at most.
const (
	SuggestDays  = 90
	SuggestLeast = 2
	SuggestLimit = 20
)

// ModeChoice is a mode a session may take.
type ModeChoice struct {
	// Mode value, or "" for following the profile's mode
	Value string
	// Title of the mode, from the options of the approvals.mode setting
	Title string
	// What choosing the mode does for the session
	About string
}

// What each mode does for a session that takes it.
var sessionAbouts = map[string]string{
	"":                     "Follow the profile's Mode setting",
	approvalsconfig.Manual: "Ask before every risky command in this session",
	approvalsconfig.Smart:  "A helper model approves clearly safe commands in this session",
	approvalsconfig.Off:    "Skip approval requests in this session",
}

// SessionChoices returns the modes a session of cfg may take, strictest first, starting with following the profile's mode. It leaves
// out every mode that asks less than the mode the managed policy pins, and it is empty while ICEBATH_YOLO_MODE governs every session,
// since no session mode applies then.
func (a *Approvals) SessionChoices(cfg *config.Config) []ModeChoice {
	if a.Launching(cfg) {
		return nil
	}
	choices := []ModeChoice{{Title: "Same as profile", About: sessionAbouts[""]}}
	for _, option := range modeOptions(cfg) {
		if belowPin(cfg, option.Value) {
			continue
		}
		choices = append(choices, ModeChoice{Value: option.Value, Title: cmp.Or(option.Title, strs.Capital(option.Value)),
			About: cmp.Or(sessionAbouts[option.Value], option.About)})
	}
	return choices
}

// Allows returns the entries of the allowlist of cfg as written and as their ${NAME} references resolve, so a kind the allowlist names
// through a reference counts as allowed.
func Allows(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	for _, held := range items(cfg, approvalsconfig.Allowlist) {
		if written := strings.TrimSpace(held.Written); written != "" {
			out[written] = true
		}
		for _, used := range uses(held) {
			out[used] = true
		}
	}
	return out
}

// modeOptions returns the options of the approvals.mode setting of cfg, strictest first, or the built-in modes when the setting
// declares none.
func modeOptions(cfg *config.Config) []config.Option {
	if _, setting, ok := cfg.Setting(approvalsconfig.Mode); ok && setting.Options != nil {
		if options := setting.Options(); len(options) > 0 {
			return options
		}
	}
	return approvalsconfig.Modes()
}
