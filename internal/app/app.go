package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type Registrant interface {
	Screens(conn *connect.Client) []tui.Screen
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Screens(conn *connect.Client) []tui.Screen {
	var screens []tui.Screen
	for _, registrant := range r.registrants {
		screens = append(screens, registrant.Screens(conn)...)
	}
	return screens
}

// Lets every registrant that holds something past the screens, such as a microphone, let go of it as the app exits, the last registered first
func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.registrants) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

type App struct {
	Registry
	// Settings of this process, whose profile keeps the logs of the app
	config *config.Config
	// Profile the window works on, which its requests carry; nil when the app's requests name no window
	window *client.Window
	// The server the window runs on is this process's own, which ends with the window, its replies and background processes with it
	own bool
	// Held while the file of the backgrounds of the terminals is read and written (background.go), and that of what they draw (graphics.go)
	backgrounds sync.Mutex
	graphics    sync.Mutex
	// The kit of the window once it runs, which the cards are reached through from outside the UI loop; nil before
	mu  sync.Mutex
	kit *tui.Kit
	// Calls the server did not answer in time that wait on the person to say they go again (unanswered.go)
	asking sync.Mutex
	asked  []chan bool
}

// Has every card of the window let go of what it drew and keeps to draw again, what it drew for another size or with all everything, as
// the memory of the process nears what it may use; nothing before the window runs
func (a *App) Shed(all bool) {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit != nil && kit.Env.Send != nil {
		kit.Env.Send(cards.ShedMsg{All: all})
	}
}

// Has the window's requests follow the profile the window runs on as /profiles switches it, and wait for their answers as Answer wait says,
// the person asked whether one the server did not answer in time goes again
func (a *App) Window(w *client.Window) {
	a.window = w
	w.Waits(a.RequestWait, a.Unanswered)
}

// Has the window's requests answered in the language of the id from their next one on
func (a *App) Speak(id string) {
	if a.window != nil {
		a.window.Speak(id)
	}
}

// Variable of the environment a profile has on this computer, the window's profile for an empty name, empty when it has none: what work
// the window does here itself reads for the profile, such as the proxy of a sign-in a page of that profile runs. A window of icebath's own
// server reads the profile's .env and secret stores, one of a server elsewhere what this computer keeps of a profile of that name
func (a *App) Getenv(profile, name string) string {
	return a.config.EnvOf(cmp.Or(profile, a.window.Profile()), name)
}

func New(cfg *config.Config) *App {
	appconfig.Register(cfg)
	return &App{config: cfg}
}

// How long the window waits for the server it is set to use as it opens, as Server wait says
func (a *App) StartupWait() time.Duration {
	return a.config.GetDuration(appconfig.StartupWait)
}

// Runs the screens until the person quits, then lets the registrants let go of what they hold
func (a *App) Run(ctx context.Context, conn *connect.Client) (err error) {
	settings := configv1connect.NewConfigServiceClient(conn)
	// What the app acts on is each setting as it is read for use, never the text the settings service shows of it
	get := func(key string) (string, error) { return Used(ctx, settings, key, "") }
	screens := a.Screens(conn)
	// The window's own screen, which holds the kit the cards are reached through from outside the UI loop
	screens = append(screens, tui.Screen{ID: lookScreen, Start: func(kit *tui.Kit) tea.Cmd {
		a.mu.Lock()
		a.kit = kit
		a.mu.Unlock()
		return nil
	}}, a.againScreen())
	styles := appv1connect.NewAppServiceClient(conn)
	if a.window != nil {
		window := a.window
		profiles := profilev1connect.NewProfileServiceClient(conn)
		// Ends the window's attendance of the profile it is on, nil before it attends one
		var leave context.CancelFunc
		// Style the app is set to wear, worn again once the styles of the profile the window switched to are read
		var saved string
		screens = append(screens, tui.Screen{ID: windowScreen, Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			appconfig.Style: func(_ *tui.Kit, value string) tea.Cmd {
				saved = text(value)
				return nil
			},
			// The window switched to another profile: its requests name that one from now on, and the styles that profile keeps take the
			// place of those of the one it left
			profileconfig.Active: func(kit *tui.Kit, value string) tea.Cmd {
				name := text(value)
				switched := name != window.Profile()
				if name == "" || !switched && leave != nil {
					return nil
				}
				// The window counts on its server as working on the profile it is on, for as long as it is on it
				if leave != nil {
					leave()
				}
				leave = attend(kit, profiles, window, name)
				if !switched {
					return nil
				}
				window.Use(name)
				// What ps and top call this window says the profile it works on now
				proc.Retitle(proc.Title{Profile: name})
				return tui.Async(func() func() tea.Cmd {
					looks := profileStyles(kit.Env.Ctx, styles)
					return func() tea.Cmd {
						// Styles read for a profile the window has left since are dropped, so a later switch's styles are never replaced
						if window.Profile() != name {
							return nil
						}
						kit.Env.Styles.Replace(stylesSource, looks)
						return kit.Wear(saved)
					}
				})
			},
		}})
	}
	defer func() { err = errors.Join(err, a.Close()) }()
	options := tui.Options{Settings: map[string]string{}, Read: get, Shown: Shown, ShellEnv: a.shellEnv}
	// The first frame is worn for the background this terminal had the run before, and what the window learns of it is kept for the next
	options.Background, options.Remember = a.background(), a.rememberBackground
	// What the terminal draws is kept for the doctor and the report of the installation
	options.Graphics = a.rememberGraphics
	// What the window says as it is suspended to the shell tells whether its replies wait with it, as they do on this process's own server
	options.Own = a.own
	// The profile the window runs on, which screens follow, such as the window's own requests and the shelf of the extensions; known here
	// rather than read, as it is no setting
	options.Settings[profileconfig.Active] = strconv.Quote(cmp.Or(a.window.Profile(), a.config.Profile()))
	if err := started(get, &options); err != nil {
		return err
	}
	if options.FrameLog && options.FrameLogFile == "" {
		options.FrameLogFile = a.frameLog()
	}
	// The windows of the last run on the profile come back while Reopen windows says so, and the windows are kept as the app quits either
	// way, so turning it on brings back the run before
	reopen, err := get(appconfig.Reopen)
	if err != nil {
		return err
	}
	if On(reopen) {
		options.Layout = a.windows()
	}
	options.Keep = a.keepWindows
	for _, key := range tui.Followed(screens) {
		if _, known := options.Settings[key]; known {
			continue
		}
		value, err := get(key)
		if err != nil {
			return err
		}
		options.Settings[key] = value
	}
	options.Styles = map[string][]theme.Theme{stylesSource: profileStyles(ctx, styles)}
	if err = tui.Run(ctx, screens, options); err != nil {
		return err
	}
	// What the registrants have to say once the window is gone goes below it in the terminal given back
	a.part(ctx, settings, os.Stdout)
	return nil
}

// Value as YAML of the setting under the key as it is read for use, every reference in its text standing for the variable it names: JSON,
// which reads as YAML, and null for a key that holds nothing. What the app and its screens act on, where the settings service shows the
// value as it is written. The profile is the window's for none
func Used(ctx context.Context, settings configv1connect.ConfigServiceClient, key, profile string) (string, error) {
	response, err := settings.Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil {
		return "", fmt.Errorf("the setting %s could not be read: %w", key, err)
	}
	if !response.GetFound() {
		return "null", nil
	}
	return response.GetJson(), nil
}

// Whether a value as YAML that the settings service shows of a setting is not the value in use: text that names a variable as ${NAME},
// which it shows as it is written, or a secret it masks. A change told with such a value is read again with Used
func Shown(value string) bool {
	return config.Referencing(value) || strings.Contains(value, config.Hidden)
}

// Whether a value as YAML that Used read is on: a toggle, or text that reads as one, as the server reads a toggle whose text names a
// variable whose value is that text
func On(value string) bool {
	var held any
	yaml.Unmarshal([]byte(value), &held)
	return cast.ToBool(held)
}

// Reads what the app starts with into the options, each setting as get reads it for use: the style, the saved keys, the frame rate
// readout and the frame log with its threshold and file, and the mouse
func started(get func(key string) (string, error), options *tui.Options) error {
	var floor, readout, logged, termux any
	for key, into := range map[string]any{appconfig.Style: &options.Style, appconfig.Keys: &options.Keys, appconfig.FrameRate: &readout,
		appconfig.FrameLog: &logged, appconfig.FrameLogFloor: &floor, appconfig.FrameLogFile: &options.FrameLogFile,
		appconfig.Tracking: &options.Mouse, appconfig.TermuxLayout: &termux} {
		value, err := get(key)
		if err != nil {
			return err
		}
		if err := yaml.Unmarshal([]byte(value), into); err != nil {
			return fmt.Errorf("the setting %s holds a value icebath can't read: %w", key, err)
		}
	}
	options.FrameRate, options.FrameLog = cast.ToBool(readout), cast.ToBool(logged)
	// The layout of Termux leaves the mouse to Termux, whose taps then bring up its keyboard
	if cast.ToBool(termux) && proc.Termux() {
		options.Mouse = wm.MouseOff
	}
	length, ok := config.Length(floor, time.Millisecond)
	if !ok {
		return fmt.Errorf("the setting %s holds a value icebath can't read: %v", appconfig.FrameLogFloor, floor)
	}
	options.FrameLogFloor = length
	return nil
}

// File of the frame log of this run when the setting names none: a new one in the logs folder of the profile, so no two runs or profiles
// write to the same file, those of earlier runs past the newest kept removed
func (a *App) frameLog() string {
	dir := filepath.Join(a.config.ProfileDir(a.config.Profile()), "logs")
	logx.Prune(dir, "frames_*.jsonl", frameLogsKept-1)
	return filepath.Join(dir, fmt.Sprintf("frames_%s_%d.jsonl", time.Now().Format("20060102-150405"), os.Getpid()))
}

// Frame logs of runs kept in the logs folder of the profile, this run's among them
const frameLogsKept = 10

// Variables of the folder and profile this window runs on as a shell of its terminal windows starts, which the shell carries so an icebath
// started in it works on the same profile, on the server of another computer too
func (a *App) shellEnv() []string {
	carried := a.config.Carried()
	if profile := a.window.Profile(); profile != "" {
		carried[config.WindowVariable] = profile
	}
	return proc.Environ(carried)
}

// Source of the styles the profile keeps in its own folder, among those the app draws with
const stylesSource = "profile"

// Styles the profile keeps in its styles folder, on the computer of the server, a file that does not read left out with a warning in the
// log
func profileStyles(ctx context.Context, service appv1connect.AppServiceClient) []theme.Theme {
	response, err := service.Skins(ctx, &appv1.SkinsRequest{})
	if err != nil {
		log.Warn().Err(err).Msg("The styles of the profile could not be read")
		return nil
	}
	var looks []theme.Theme
	for _, style := range response.GetSkins() {
		look, err := theme.Parse(style.GetName(), style.GetData())
		if err != nil {
			log.Warn().Str("style", style.GetName()).Err(err).Msg("A style of the profile does not read")
			continue
		}
		looks = append(looks, look)
	}
	return looks
}

// Screen that keeps the window's requests and the styles of its profile on the profile the window runs on
const windowScreen = "window"

// Screen that keeps the look of the window to the settings and holds the kit of the window
const lookScreen = "look"

// Pause before a window attends its profile again once its stream broke, such as when its server restarts, doubled each time to the most
const (
	attendPause     = time.Second
	attendPauseMost = 30 * time.Second
)

// Keeps the window counted on its server as working on the profile until the cancel, and follows what becomes of that profile: renamed,
// the window works on it under its new name; deleted, or gone while the window could not hear of it, the window works on the default
// profile. Each is said as it happens. A stream that breaks is opened again after a pause
func attend(kit *tui.Kit, profiles profilev1connect.ProfileServiceClient, window *client.Window, name string) context.CancelFunc {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	// Moves the window to the profile, on the app's loop, unless the window left the profile it attended meanwhile
	follow := func(to, said string, level wm.Level) {
		kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil || window.Profile() != name {
				return nil
			}
			return tea.Batch(kit.Changed(profileconfig.Active, strconv.Quote(to)), kit.WM.Toast(said, level, wm.DefaultToastTTL))
		})
	}
	go func() {
		pause := attendPause
		for ctx.Err() == nil {
			stream, err := profiles.Attend(ctx, &profilev1.AttendRequest{Profile: name})
			if err == nil {
				for {
					var told *profilev1.AttendResponse
					if told, err = stream.Receive(); err != nil {
						break
					}
					pause = attendPause
					switch change := told.GetChange().(type) {
					case *profilev1.AttendResponse_Renamed:
						follow(change.Renamed, name+" is called "+change.Renamed+" now. This window follows it.", wm.Info)
					case *profilev1.AttendResponse_Deleted:
						follow(profile.Default, name+" was deleted, so this window works on the default profile now.", wm.Warn)
					}
				}
				stream.Close()
			}
			if ctx.Err() != nil {
				return
			}
			if connect.CodeOf(err) == connect.CodeNotFound {
				follow(profile.Default, name+" is no longer there, so this window works on the default profile now.", wm.Warn)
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

// Text a value holds as YAML, such as the name of a profile or a style, else the value itself
func text(value string) string {
	var name string
	if yaml.Unmarshal([]byte(value), &name) == nil && name != "" {
		return name
	}
	return strings.TrimSpace(value)
}
