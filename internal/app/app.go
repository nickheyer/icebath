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
	"github.com/nickheyer/icebath/v2/internal/server"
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
	// Settings of this process
	config *config.Config
	// The terminal's window, whose requests carry its profile. nil when requests name no window
	window *client.Window
	// The terminal runs on this process's own server, otherwise on the server at remote
	own    bool
	remote string
	// Profile the terminal started on and the server it first used (empty for its own). The layout is saved under them
	home, started string
	// Whether Server was called yet
	named bool
	// Layout handed to the next run after a reconnect, nil for none. Under mu
	carried *wm.Layout
	// Whether switching to the profile needs a connection to another server. nil for never
	connecting func(profile string) bool
	// The kit while the app runs, and what ends the run for a reconnect. nil otherwise
	mu  sync.Mutex
	kit *tui.Kit
	end context.CancelCauseFunc
	// Calls the server did not answer in time that wait on the user to say they go again (unanswered.go)
	asking sync.Mutex
	asked  []chan bool
	// Lines to show once the app opens. Under mu
	saying []string
	// The server of the window's profile that did not answer as the terminal connected, under mu
	fell fallback
	// Why the window can't move to the server a profile uses, as the kit's Refuses says it. nil for nothing
	refusing func(profile, backend, then string) string
}

// Sets why the window can't move to the server a profile uses, which every screen that would move it asks first
func (a *App) Refusing(refusing func(profile, backend, then string) string) {
	a.refusing = refusing
}

// A server of the window's profile that did not answer, so the terminal runs on its own: its address as a user reads it, empty while the
// terminal runs where its profile says, whether it answered a later asking, and what moves the terminal there given the sessions the
// windows show, failing with why it can't
type fallback struct {
	address string
	answers bool
	move    func(shown []tui.Shown) error
}

// Command that moves the terminal to the server of its profile once that server answers again
const RejoinCommand = "server.rejoin"

// Screen of that command
const rejoinScreen = "rejoin"

// Says the terminal runs on its own server because the server of its profile at the address did not answer, and how to move there once it
// does. An empty address says it runs where its profile says
func (a *App) FellBack(address string, move func(shown []tui.Shown) error) {
	a.mu.Lock()
	a.fell = fallback{address: address, move: move}
	kit := a.kit
	a.mu.Unlock()
	a.restatus(kit)
}

// Says the server the terminal fell back from answers again, which the bar then offers to move to
func (a *App) Answers() {
	a.mu.Lock()
	a.fell.answers = a.fell.address != ""
	kit := a.kit
	a.mu.Unlock()
	a.restatus(kit)
}

// Has the bar ask the app's part of it again, on the app's loop
func (a *App) restatus(kit *tui.Kit) {
	if kit != nil {
		kit.Apply(func() tea.Cmd {
			kit.Restatus()
			return nil
		})
	}
}

// The app's part of the bar: the server the terminal fell back from, once it answers again, as the item waiting on the user
func (a *App) report(status *wm.Status) {
	a.mu.Lock()
	fell := a.fell
	a.mu.Unlock()
	if fell.answers && status.Notice.Text == "" {
		status.Notice = wm.Notice{Text: "The server at " + fell.address + " is responding again.", Signal: wm.Fresh, Action: RejoinCommand}
	}
}

// Moves the terminal to the server it fell back from, off the app's loop, saying why when it can't
func (a *App) rejoin(kit *tui.Kit) tea.Cmd {
	a.mu.Lock()
	move := a.fell.move
	a.mu.Unlock()
	if move == nil {
		return nil
	}
	shown := kit.Shown()
	return tui.Async(func() func() tea.Cmd {
		err := move(shown)
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(err.Error(), wm.Warn, wm.DefaultToastTTL)
			}
			return nil
		}
	})
}

// Shows a line in the terminal now, or as soon as the app opens
func (a *App) Say(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	a.mu.Lock()
	kit := a.kit
	if kit == nil {
		a.saying = append(a.saying, text)
	}
	a.mu.Unlock()
	if kit != nil {
		kit.Apply(func() tea.Cmd { return kit.WM.Toast(text, wm.Warn, sayLife) })
	}
}

// How long a line from Say stays on screen
const sayLife = 12 * time.Second

// Takes the lines not shown yet, for a terminal that runs a command instead of the app
func (a *App) Unsaid() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	saying := a.saying
	a.saying = nil
	return saying
}

// Error a run ends with when the terminal must connect to the server of another profile
type Reconnect struct {
	Profile string
}

func (r *Reconnect) Error() string {
	return "reconnecting for profile " + r.Profile
}

// Sets the server the terminal uses (empty for its own) and, on the first call, the start profile its layout is saved under
func (a *App) Server(address, profile string) {
	a.own, a.remote = address == "", address
	if !a.named {
		a.named, a.home, a.started = true, profile, address
	}
}

// Sets how to tell whether switching to a profile needs a connection to another server
func (a *App) Connecting(connecting func(profile string) bool) {
	a.connecting = connecting
}

// Ends the running app so the terminal connects again for the profile, keeping its layout. Does nothing when the app is not running
func (a *App) Reconnect(profile string) {
	a.mu.Lock()
	kit, end := a.kit, a.end
	a.mu.Unlock()
	if kit == nil || end == nil {
		return
	}
	kit.Apply(func() tea.Cmd {
		a.carry(kit.WM.Layout())
		end(&Reconnect{Profile: profile})
		return nil
	})
}

// Has every card of the window let go of what it drew and keeps to draw again, what it drew for another size or with all everything, as
// the memory of the process nears what it may use. Nothing before the window runs
func (a *App) Shed(all bool) {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit != nil && kit.Env.Send != nil {
		kit.Env.Send(cards.ShedMsg{All: all})
	}
}

// Has the window's requests follow the profile the window runs on as /profiles switches it, and wait for their answers as Answer wait says,
// the user asked whether one the server did not answer in time goes again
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

// Environment variable for work this terminal does itself, such as a sign-in's proxy: the profile's value (the window's profile for an
// empty name) on this terminal's own server, this computer's own value on another computer's server
func (a *App) Getenv(profile, name string) string {
	if !a.own {
		return a.config.Computer(name)
	}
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

// Run runs the screens until the user quits, then closes the registrants. It returns a *Reconnect when the terminal must move to another
// server.
func (a *App) Run(ctx context.Context, conn *connect.Client) (err error) {
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	a.mu.Lock()
	a.end = end
	a.mu.Unlock()
	settings := configv1connect.NewConfigServiceClient(conn)
	// What the app acts on is each setting as it is read for use, never the text the settings service shows of it
	get := func(key string) (string, error) { return Used(ctx, settings, key, "") }
	screens := a.Screens(conn)
	// The window's own screen, which holds the kit the cards are reached through from outside the UI loop
	screens = append(screens, tui.Screen{ID: lookScreen, Start: func(kit *tui.Kit) tea.Cmd {
		a.mu.Lock()
		a.kit = kit
		saying := a.saying
		a.saying = nil
		a.mu.Unlock()
		// The bar offers the move to the server the terminal fell back from, once it answers again. A move that would leave work of
		// this terminal's own server is refused first
		kit.Report(a.report)
		kit.SetRefusing(a.refusing)
		var cmds []tea.Cmd
		for _, text := range saying {
			cmds = append(cmds, kit.WM.Toast(text, wm.Warn, sayLife))
		}
		return tea.Batch(cmds...)
	}}, a.againScreen(), tui.Screen{ID: rejoinScreen, Command: RejoinCommand, Group: tui.GroupApp, Title: "Profile's server",
		// Offered only while the terminal runs on its own server because the server of its profile did not answer
		Ready: func(*tui.Kit) bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.fell.address != ""
		},
		Open: func(kit *tui.Kit, _ string) tea.Cmd { return a.rejoin(kit) }})
	// Lines said between runs wait for the next one
	defer func() {
		a.mu.Lock()
		a.kit, a.end = nil, nil
		a.mu.Unlock()
	}()
	styles := appv1connect.NewAppServiceClient(conn)
	if a.window != nil {
		window := a.window
		profiles := profilev1connect.NewProfileServiceClient(conn)
		// End the attendance and the settings watch of the current profile. nil before the first
		var leave, unwatch context.CancelFunc
		// Style the app is set to wear, worn again once the styles of the profile the window switched to are read
		var saved string
		screens = append(screens, tui.Screen{ID: windowScreen, Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			appconfig.Style: func(_ *tui.Kit, value string) tea.Cmd {
				saved = text(value)
				return nil
			},
			// The window switched profiles: its requests name the new one and its styles replace the old ones. A profile set to another
			// server ends the run so the terminal connects there
			profileconfig.Active: func(kit *tui.Kit, value string) tea.Cmd {
				name := text(value)
				switched := name != window.Profile()
				if name == "" || !switched && leave != nil {
					return nil
				}
				if switched && a.connecting != nil && a.connecting(name) {
					a.carry(kit.WM.Layout())
					end(&Reconnect{Profile: name})
					return nil
				}
				// Attend the profile on the server and watch the settings the screens follow
				if leave != nil {
					leave()
				}
				if unwatch != nil {
					unwatch()
				}
				leave = attend(kit, profiles, window, name)
				unwatch = watchSettings(kit, settings, tui.Followed(kit.Screens()), name)
				if !switched {
					return nil
				}
				window.Use(name)
				// The process title shows the new profile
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
	// The window's profile, which screens follow. It is not a stored setting
	options.Settings[profileconfig.Active] = strconv.Quote(cmp.Or(a.window.Profile(), a.home, a.config.Profile()))
	if err := started(get, &options); err != nil {
		return err
	}
	if options.FrameLog && options.FrameLogFile == "" {
		options.FrameLogFile = a.frameLog()
	}
	// The window opens the layout carried over from a reconnect, otherwise the saved layout. The saved windows reopen only while Reopen
	// windows is on, and the layout is saved either way
	reopen, err := get(appconfig.Reopen)
	if err != nil {
		return err
	}
	if carried := a.takeCarried(); carried != nil {
		options.Layout = carried
	} else if saved := a.windows(); saved != nil {
		if !On(reopen) {
			*saved = saved.Preferences()
		}
		options.Layout = saved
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
	// A run ended for a reconnect prints nothing below the app
	if again, ok := context.Cause(ctx).(*Reconnect); ok {
		return again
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
			return fmt.Errorf("the setting %s has a value icebath can't read: %w", key, err)
		}
	}
	options.FrameRate, options.FrameLog = cast.ToBool(readout), cast.ToBool(logged)
	// The layout of Termux leaves the mouse to Termux, whose taps then bring up its keyboard
	if cast.ToBool(termux) && proc.Termux() {
		options.Mouse = wm.MouseOff
	}
	length, ok := config.Length(floor, time.Millisecond)
	if !ok {
		return fmt.Errorf("the setting %s has a value icebath can't read: %v", appconfig.FrameLogFloor, floor)
	}
	options.FrameLogFloor = length
	return nil
}

// New frame log file in the logs folder of the profile the terminal started on, pruning old ones. Used when the setting names no file
func (a *App) frameLog() string {
	profile := a.config.Profile()
	if a.own && a.home != "" {
		profile = a.home
	}
	dir := filepath.Join(a.config.ProfileDir(profile), "logs")
	logx.Prune(dir, "frames_*.jsonl", frameLogsKept-1)
	return filepath.Join(dir, fmt.Sprintf("frames_%s_%d.jsonl", time.Now().Format("20060102-150405"), os.Getpid()))
}

// Frame logs of runs kept in the logs folder of the profile, this run's among them
const frameLogsKept = 10

// Environment for a shell started in a window, so icebath run inside it opens on the same settings folder and profile. On another
// computer's server it carries the start profile, which names that server, and the window's profile there
func (a *App) shellEnv() []string {
	if a.own {
		return proc.Environ(a.config.In(cmp.Or(a.window.Profile(), a.config.Profile())).Carried())
	}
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
		log.Warn().Err(err).Msg("The profile's styles could not be read")
		return nil
	}
	var looks []theme.Theme
	for _, style := range response.GetSkins() {
		look, err := theme.Parse(style.GetName(), style.GetData())
		if err != nil {
			log.Warn().Str("style", style.GetName()).Err(err).Msg("A profile style could not be parsed")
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

// attendPause is the pause before a window attends its profile again once its stream broke, such as when its server restarts. It doubles
// with each stream that broke soon after it opened, up to the pause limit that the server allows a window that is still connected
// (server.AttendPauseMost), and starts over after a stream that stayed open.
const (
	attendPause     = time.Second
	attendPauseMost = server.AttendPauseMost
)

// attend keeps the window counted on its server as working on the profile until the cancel, and follows that profile: when it is renamed,
// the window works on it under its new name, and when it is deleted, or removed while the window could not hear about it, the window works
// on the default profile. Each change is shown as it happens. A stream that breaks is opened again after a pause.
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
			opened := time.Now()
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
				// A stream that stayed open longer than the pause before it reached the server, so the next attempt waits the shortest pause
				if time.Since(opened) > pause {
					pause = attendPause
				}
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

// Watches the settings the screens follow for changes made elsewhere (another terminal, the server, a hand edit) until cancelled,
// reopening a broken stream after a pause
func watchSettings(kit *tui.Kit, settings configv1connect.ConfigServiceClient, followed []string, profile string) context.CancelFunc {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	// The window's profile is not a stored setting
	keys := slices.DeleteFunc(slices.Clone(followed), func(key string) bool { return key == profileconfig.Active })
	if len(keys) == 0 {
		return cancel
	}
	go func() {
		pause := attendPause
		for ctx.Err() == nil {
			stream, err := settings.Watch(ctx, &configv1.WatchRequest{Profile: profile, Keys: keys})
			if err == nil {
				for {
					var told *configv1.WatchResponse
					if told, err = stream.Receive(); err != nil {
						break
					}
					pause = attendPause
					changes := told.GetChanges()
					kit.Apply(func() tea.Cmd {
						if ctx.Err() != nil {
							return nil
						}
						var cmds []tea.Cmd
						for _, change := range changes {
							value := "null"
							if change.GetFound() {
								value = change.GetJson()
							}
							cmds = append(cmds, kit.Changed(change.GetKey(), value))
						}
						return tea.Batch(cmds...)
					})
				}
				stream.Close()
			}
			// Stop on cancel, or when the server has no watch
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

// Text a value holds as YAML, such as the name of a profile or a style, otherwise the value itself
func text(value string) string {
	var name string
	if yaml.Unmarshal([]byte(value), &name) == nil && name != "" {
		return name
	}
	return strings.TrimSpace(value)
}
