package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	appserver "github.com/nickheyer/icebath/v2/internal/app/server"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/display"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/stylefile"
)

// Words of /style and its usage line.
const (
	styleList  = "list"
	styleUse   = "use"
	styleSet   = "set"
	styleUsage = "Usage: /style [name], /style list, /style use <name>, or /style set <color> <#rrggbb> [style]."
)

// Names of the commands a client performs itself. Each is the target of a client action and the name of its client feature.
const (
	palette       = "palette"
	redraw        = "redraw"
	suspend       = "suspend"
	terminal      = "terminal"
	terminalSetup = "terminal-setup"
	device        = "device"
	keys          = "keys"
)

// mouseSaid names each mouse tracking mode in a sentence.
func mouseSaid(mode string) string {
	switch mode {
	case display.MouseAll:
		return "all events"
	case display.MouseOff:
		return "off"
	}
	return "clicks and wheel"
}

type commands struct {
	// styles lists and edits styles under the lock AppService edits them under.
	styles *appserver.Verbs
}

// Register adds the commands for how a client looks and takes input, and the commands a client performs itself.
func Register(registry *slash.Registry, styles *appserver.Verbs) {
	registry.Register(commands{styles: styles})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "style",
			Usage:       "[name | list | use <name> | set <color> <#rrggbb> [style]]",
			Help:        "Change colors and borders, list available styles, or tweak one color",
			Run:         c.style,
			Values:      c.styleValues,
			LocalOnly:   true,
			Sessionless: true,
			Setting:     appconfig.Style,
			UiAction:    slash.OpenView("style"),
		},
		{
			Name:        "theme",
			Usage:       "[auto|light|dark|status]",
			Help:        "Switch between light and dark colors, or follow the system",
			Run:         c.theme,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(appconfig.Mode),
		},
		{
			Name:        "indicator",
			Usage:       "[" + strings.Join(display.Indicators, "|") + "|status]",
			Help:        "Change busy spinner symbols",
			Run:         c.indicator,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(appconfig.Indicator),
		},
		{
			Name:        "mouse",
			Aliases:     []string{"scroll"},
			Usage:       "[" + strings.Join(display.MouseWords, "|") + "|status]",
			Help:        "Change terminal mouse tracking mode",
			Run:         c.mouse,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenSetting(appconfig.Tracking),
		},
		{
			Name:        keys,
			Aliases:     []string{"keybindings", "shortcuts"},
			Usage:       "[words to search | edit | export [file] | import <file> | reload | reset | option on|off | vi on|off | status]",
			Help:        "Edit, import, or export keyboard shortcuts, or toggle vi and Option keys",
			Run:         c.keys,
			LocalOnly:   true,
			Sessionless: true,
			Setting:     appconfig.Keys,
			UiAction:    slash.OpenView(keys),
		},
		{
			Name:        palette,
			Help:        "Search all commands",
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    slash.ClientAction(palette),
		},
		{
			Name:        redraw,
			Help:        "Redraw the screen",
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    slash.ClientAction(redraw),
		},
		{
			Name:        suspend,
			Help:        "Suspend icebath, use fg to resume",
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    slash.ClientAction(suspend),
		},
		{
			Name:        terminal,
			Usage:       "[command]",
			Help:        "Open a shell in a new window",
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    slash.ClientAction(terminal),
		},
		{
			Name:        terminalSetup,
			Usage:       "[terminal | undo [terminal]]",
			Help:        "Configure terminal keyboard support",
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    slash.ClientAction(terminalSetup),
		},
		{
			Name:        device,
			Usage:       "[off | ask | always]",
			Help:        "Let a remote agent act on the computer this client runs on",
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    slash.ClientAction(device),
		},
	}
}

// ClientFeatures returns the client features of the commands here that a client performs itself, for a client that performs them
// all to declare.
func ClientFeatures() []string {
	var out []string
	for _, target := range []string{palette, redraw, suspend, terminal, terminalSetup, device, keys} {
		out = append(out, slash.ActionFeature(target))
	}
	return out
}

// styleValues offers the words of /style and the names of the styles and colors they take.
func (c commands) styleValues(ctx context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	offered := func() []slash.Value {
		styles, _ := c.styles.Styles(ctx, ask.Config)
		out := make([]slash.Value, 0, len(styles))
		for _, style := range styles {
			about := "style"
			if style.GetActive() {
				about = "current style"
			}
			out = append(out, slash.Value{Text: style.GetName(), About: about})
		}
		return out
	}
	switch len(ask.Words) {
	case 0:
		return append([]slash.Value{
			{Text: styleUse, About: "Apply a style"},
			{Text: styleList, About: "List available styles"},
			{Text: styleSet, About: "Change one color"},
		}, offered()...)
	case 1:
		switch strings.ToLower(ask.Words[0]) {
		case styleUse:
			return offered()
		case styleSet:
			parts := stylefile.Parts()
			out := make([]slash.Value, 0, len(parts))
			for _, part := range parts {
				out = append(out, slash.Value{Text: part, About: "color"})
			}
			return out
		}
	case 3:
		if strings.ToLower(ask.Words[0]) == styleSet {
			return offered()
		}
	}
	return nil
}

// style lists the styles, applies one, or changes one color of one, through the verbs AppService uses.
func (c commands) style(ctx context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	words := strings.Fields(call.Argument)
	first := ""
	if len(words) > 0 {
		first = strings.ToLower(words[0])
	}
	switch {
	case len(words) == 0:
		call.Open(slash.OpenView("style"))
		return c.listed(ctx, cfg), nil
	case first == styleList && len(words) == 1:
		return c.listed(ctx, cfg), nil
	case first == styleUse && len(words) == 2:
		return c.wear(ctx, cfg, words[1])
	case first == styleSet && (len(words) == 3 || len(words) == 4):
		named := ""
		if len(words) == 4 {
			named = words[3]
		}
		return c.paint(ctx, cfg, words[1], words[2], named)
	case first == styleList || first == styleUse || first == styleSet || len(words) > 1:
		return "", errors.New(styleUsage)
	}
	return c.wear(ctx, cfg, words[0])
}

// listed names every style, where each comes from, and which one is active.
func (c commands) listed(ctx context.Context, cfg *config.Config) string {
	styles, _ := c.styles.Styles(ctx, cfg)
	listed := make([]string, 0, len(styles))
	for _, style := range styles {
		line := style.GetName()
		switch style.GetSource() {
		case appv1.StyleSource_STYLE_SOURCE_PROFILE:
			line += " (profile file " + style.GetFile() + ")"
		case appv1.StyleSource_STYLE_SOURCE_EXTENSION:
			line += " (extension " + style.GetExtension() + ")"
		}
		if style.GetActive() {
			line += " [active]"
		}
		listed = append(listed, line)
	}
	return "Styles: " + strings.Join(listed, ", ") + "."
}

func (c commands) wear(ctx context.Context, cfg *config.Config, name string) (string, error) {
	worn, err := c.styles.Wear(ctx, cfg, name)
	if err != nil {
		return "", errors.New(rpcerr.Reason(ctx, err))
	}
	return "Active style set to " + worn + ".", nil
}

func (c commands) paint(ctx context.Context, cfg *config.Config, part, color, named string) (string, error) {
	painted, err := c.styles.Paint(ctx, cfg, part, color, named)
	if err != nil {
		return "", errors.New(rpcerr.Reason(ctx, err))
	}
	said := "Set " + strings.ToLower(strings.TrimSpace(part)) + " to " + strings.TrimSpace(color) + " in " + painted.GetFile() + "."
	if painted.GetForked() {
		said += " Switched to the style " + painted.GetStyle() + ", so the style it was copied from stays as it was."
	}
	return said, nil
}

func (c commands) theme(ctx context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	mode := strings.ToLower(strings.TrimSpace(call.Argument))
	current := cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(appconfig.Mode))), appconfig.ModeAuto)
	switch mode {
	case "":
		call.Open(slash.OpenSetting(appconfig.Mode))
		_, active := c.styles.Styles(ctx, cfg)
		return "Color mode is " + current + ". Active style: " + active + ".", nil
	case "status", "show":
		_, active := c.styles.Styles(ctx, cfg)
		return "Color mode is " + current + ". Active style: " + active + ".", nil
	case appconfig.ModeAuto, appconfig.ModeLight, appconfig.ModeDark:
		if err := cfg.Change(appconfig.Mode, mode); err != nil {
			return "", fmt.Errorf("Could not change the color mode: %s", strs.Full(err.Error()))
		}
		return "Color mode set to " + mode + ".", nil
	}
	return "", errors.New("Unknown color mode " + strs.Typed(mode) + ". Use auto, light, or dark.")
}

func (c commands) indicator(_ context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	current := cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(appconfig.Indicator))), display.IndicatorUnicode)
	arg := strings.TrimSpace(call.Argument)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Busy indicator is " + current + ".", nil
	}
	next, ok := display.Indicator(arg, current)
	if !ok {
		return "", errors.New("Unknown busy indicator " + strs.Typed(arg) + ". Use " + strs.Or(display.Indicators) + ".")
	}
	if err := cfg.Change(appconfig.Indicator, next); err != nil {
		return "", fmt.Errorf("Could not change the busy indicator: %s", strs.Full(err.Error()))
	}
	return "Busy indicator set to " + next + ".", nil
}

func (c commands) mouse(_ context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	current := cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(appconfig.Tracking))), display.MouseClicks)
	arg := strings.TrimSpace(call.Argument)
	if strings.EqualFold(arg, "status") || strings.EqualFold(arg, "show") {
		return "Mouse tracking is " + mouseSaid(current) + ".", nil
	}
	next, ok := display.Mouse(arg, current)
	if !ok {
		return "", errors.New("Unknown mouse mode " + strs.Typed(arg) + ". Use " + strs.Or(display.MouseWords) + ".")
	}
	if err := cfg.Change(appconfig.Tracking, next); err != nil {
		return "", fmt.Errorf("Could not change mouse tracking: %s", strs.Full(err.Error()))
	}
	said := "Mouse tracking set to " + mouseSaid(next) + "."
	if next != display.MouseOff && cfg.GetBool(appconfig.TermuxLayout) {
		said += " In Termux, taps still go to Termux so they open the keyboard, while Termux layout is on."
	}
	return said, nil
}

// keys changes the shortcut settings the server holds. Editing, importing, exporting and reloading a keymap work on files and keys
// of the client's own computer, so they are handed to a client that declared it performs them, and answered in text for any other.
func (c commands) keys(_ context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	arg := strings.TrimSpace(call.Argument)
	words := strings.Fields(arg)
	first := ""
	if len(words) > 0 {
		first = strings.ToLower(words[0])
	}
	flag := func(key, title string) (string, error) {
		if len(words) != 2 || !strings.EqualFold(words[1], "on") && !strings.EqualFold(words[1], "off") {
			return "", errors.New("Say on or off for " + title + ", such as /keys " + first + " on.")
		}
		on := strings.EqualFold(words[1], "on")
		if err := cfg.Change(key, on); err != nil {
			return "", fmt.Errorf("Could not change %s: %s", title, strs.Full(err.Error()))
		}
		return title + " is " + onOff(on) + ".", nil
	}
	switch {
	case first == "status" && len(words) == 1:
		return keysStatus(cfg), nil
	case first == "option":
		return flag(appconfig.Option, "Option as Alt")
	case first == "vi":
		return flag(appconfig.Vim, "Vi keys")
	case first == "reset" && len(words) == 1:
		if err := cfg.Change(appconfig.Keys, map[string]any{}); err != nil {
			return "", fmt.Errorf("Could not reset the shortcuts: %s", strs.Full(err.Error()))
		}
		return "All shortcuts are back to their defaults.", nil
	case first == "export" && !call.Performs(keys):
		return changedKeys(cfg), nil
	case first == "import" && len(words) < 2:
		return "", errors.New("Name the keymap file to import, such as /keys import keys.yaml.")
	case first == "edit" || first == "export" || first == "import" || first == "reload":
		if !call.Performs(keys) {
			return "", errors.New("/keys " + first + " works on a keymap file on the computer the client runs on, and this client does not " +
				"offer it. /keys export lists the shortcuts you changed, and Shortcuts in /settings changes one at a time.")
		}
		call.Open(slash.ClientAction(keys).WithArgument(arg))
		return "", nil
	}
	call.Open(slash.OpenView(keys).WithArgument(arg))
	return keysStatus(cfg), nil
}

// changed returns the shortcuts the profile changed from their defaults, keyed by action.
func changed(cfg *config.Config) map[string]any {
	saved, _ := cfg.Get(appconfig.Keys).(map[string]any)
	return saved
}

// keysStatus says how the keyboard settings stand.
func keysStatus(cfg *config.Config) string {
	return "Vi keys: " + onOff(cfg.GetBool(appconfig.Vim)) + ". Option as Alt: " + onOff(cfg.GetBool(appconfig.Option)) +
		". " + strs.Capital(strs.Count(len(changed(cfg)), "changed shortcut")) + "."
}

// changedKeys lists every shortcut the profile changed from its default, one action a line.
func changedKeys(cfg *config.Config) string {
	saved := changed(cfg)
	if len(saved) == 0 {
		return "No shortcut is changed from its default."
	}
	var out strings.Builder
	out.WriteString(strs.Capital(strs.Count(len(saved), "changed shortcut")) + ":\n")
	for _, action := range slices.Sorted(maps.Keys(saved)) {
		fmt.Fprintf(&out, "- %s: %s\n", action, bound(saved[action]))
	}
	return strings.TrimRight(out.String(), "\n")
}

// bound names the keys saved for one action, which a settings file holds as one key or a list of keys.
func bound(value any) string {
	var keys []string
	switch held := value.(type) {
	case []any:
		for _, key := range held {
			keys = append(keys, fmt.Sprint(key))
		}
	case []string:
		keys = held
	default:
		keys = []string{fmt.Sprint(value)}
	}
	if len(keys) == 0 {
		return "no key"
	}
	return strs.And(keys)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
