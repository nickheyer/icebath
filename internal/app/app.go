package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
	"github.com/nickheyer/icebath/v2/pkg/display"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/registry"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type Registrant interface {
	Screens(conn *connect.Client) []tui.Screen
}

type Registry struct {
	registrants registry.List[Registrant]
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

func (r *Registry) Screens(conn *connect.Client) []tui.Screen {
	var screens []tui.Screen
	for _, registrant := range r.registrants.All() {
		screens = append(screens, registrant.Screens(conn)...)
	}
	return screens
}

// Closes every registrant that keeps a resource beyond its screens, for example a microphone, when the app exits. The last registered
// closes first
func (r *Registry) Close() error {
	return r.registrants.Close()
}

type App struct {
	Registry
	// Settings for this process
	config *config.Config
	// The terminal's window. Its requests carry its profile. nil when requests come without a window
	window *client.Window
	// The terminal runs on this process's own server, otherwise on the server at remote
	own    bool
	remote string
	// Start profile for this terminal and the first server it used, empty when that was its own server. The layout is saved under both
	home, started string
	// Whether Server was called yet
	named bool
	// Layout kept for the next run after a reconnect, nil when no layout waits. Guarded by mu
	carried *wm.Layout
	// Reports whether a switch to the profile needs a connection to another server. nil when no profile uses another server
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
	// Fallback state for the server the window's profile uses, when it did not answer while the terminal connected. Guarded by mu
	fell fallback
	// Gives the reason the window can't move to the server a profile uses, in the form the kit's Refuses expects. nil when nothing refuses
	refusing func(profile, backend, then string) string
}

// Sets why the window can't move to the server a profile uses, which every screen that would move it asks first
func (a *App) Refusing(refusing func(profile, backend, then string) string) {
	a.refusing = refusing
}

// A fallback describes a profile's server that did not answer, so the terminal runs on its own server. It keeps the address in the form a
// user reads, which is empty while the terminal runs on its profile's server, whether the server answered a later check, and the function
// that moves the terminal there. That function takes the sessions the windows show and returns the reason when it can't move
type fallback struct {
	address string
	answers bool
	move    func(shown []tui.Shown) error
}

// Command that moves the terminal to its profile's server after that server answers again
const RejoinCommand = "server.rejoin"

// Screen for that command
const rejoinScreen = "rejoin"

// FellBack records that the terminal runs on its own server because its profile's server at the address did not answer, with the function
// that moves it there later. An empty address means the terminal runs on its profile's server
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

// Makes the bar read the app's status part again, on the app's loop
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

// Reconnect is the error a run ends with when the terminal must connect to another profile's server
type Reconnect struct {
	Profile string
}

func (r *Reconnect) Error() string {
	return "reconnecting for profile " + r.Profile
}

// Server sets the server the terminal uses, empty when it is the terminal's own server. The first call also sets the start profile, and
// the layout is saved under that profile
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

// Shed makes every card in the window drop cached drawings: only the drawings for another size, or every drawing when all is set. It runs
// when the process's memory nears its limit, and does nothing before the window runs
func (a *App) Shed(all bool) {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit != nil && kit.Env.Send != nil {
		kit.Env.Send(cards.ShedMsg{All: all})
	}
}

// Window gives the app its window. The window's requests follow the profile that /profiles switches the window to. They wait for answers
// as long as the Request timeout setting allows, and the user is asked whether to retry a request the server did not answer in time
func (a *App) Window(w *client.Window) {
	a.window = w
	w.Waits(a.RequestWait, a.Unanswered)
}

// Speak makes the server answer the window's requests in the language with the id, starting with the next request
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

// New returns the terminal app over settings that already have the app's sections registered
func New(cfg *config.Config) *App {
	return &App{config: cfg}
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
	// The app acts on each setting's value in use, never on the text the settings service shows for it
	get := func(key string) (string, error) { return Used(ctx, settings, key, "") }
	screens := a.Screens(conn)
	// The window's own screen, which holds the kit the cards are reached through from outside the UI loop
	screens = append(screens, tui.Screen{ID: lookScreen, Start: func(kit *tui.Kit) tea.Cmd {
		a.mu.Lock()
		a.kit = kit
		saying := a.saying
		a.saying = nil
		a.mu.Unlock()
		// The bar offers the move to the server the terminal fell back from after that server answers again. A move that would leave
		// work behind on this terminal's own server is refused first
		kit.Report(a.report)
		kit.SetRefusing(a.refusing)
		var cmds []tea.Cmd
		for _, text := range saying {
			cmds = append(cmds, kit.WM.Toast(text, wm.Warn, sayLife))
		}
		return tea.Batch(cmds...)
	}}, a.againScreen(), tui.Screen{ID: rejoinScreen, Command: RejoinCommand, Group: tui.GroupApp, Title: "Profile's server",
		// The command is offered only while the terminal runs on its own server because its profile's server did not answer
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
		// Cancel functions for the current profile's attendance and settings watch. Both are nil before the first profile
		var leave, unwatch context.CancelFunc
		// Style from the setting. It is applied again after the styles for the window's new profile are read
		var saved string
		screens = append(screens, tui.Screen{ID: windowScreen, Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			appconfig.Style: func(_ *tui.Kit, value string) tea.Cmd {
				saved = text(value)
				return nil
			},
			// The window switched profiles: its requests carry the new profile and the new profile's styles replace the old styles. A
			// profile set to another server ends the run so the terminal connects there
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
				// Attends the profile on the server and watches the settings the screens follow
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
	// The first frame uses the background this terminal had in the previous run. The window's newly learned background is saved for the
	// next run
	options.Background, options.Remember = a.background(), a.rememberBackground
	// The terminal's drawing abilities are saved for the doctor and the installation report
	options.Graphics = a.rememberGraphics
	// The suspend message says whether replies wait with the window, which is true on this process's own server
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
	// Once the window is gone, the app prints the style's goodbye line and the registrants' parting lines below it in the restored terminal
	a.part(ctx, settings, os.Stdout)
	return nil
}

// Used returns the setting's value in use as YAML, with every reference in its text replaced by the variable's value. The answer is JSON,
// which is valid YAML, and null when the key has no value. The app and its screens act on this value, while the settings service shows
// the written value. An empty profile means the window's profile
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

// Shown reports whether a YAML value from the settings service differs from the value in use: text that refers to a variable as ${NAME},
// which the service shows unresolved, or a secret the service masks. A change that arrives with such a value is read again with Used
func Shown(value string) bool {
	return config.Referencing(value) || strings.Contains(value, config.Hidden)
}

// On reports whether a YAML value from Used is on: a toggle, or text that reads as a toggle. The server reads a toggle the same way when
// its text refers to a variable with that text as its value
func On(value string) bool {
	var held any
	yaml.Unmarshal([]byte(value), &held)
	return cast.ToBool(held)
}

// Reads the app's startup settings into the options, each through get: the style, the saved keys, the frame rate readout, the frame log
// with its threshold and file, and the mouse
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
	// The Termux layout gives the mouse to Termux, so taps open the Termux keyboard
	if cast.ToBool(termux) && proc.Termux() {
		options.Mouse = display.MouseOff
	}
	length, ok := config.Length(floor, time.Millisecond)
	if !ok {
		return fmt.Errorf("the setting %s has a value icebath can't read: %v", appconfig.FrameLogFloor, floor)
	}
	options.FrameLogFloor = length
	return nil
}

// Returns a new frame log file in the logs folder for the terminal's start profile, and prunes old frame logs. It is used when the setting
// has no file
func (a *App) frameLog() string {
	profile := a.config.Profile()
	if a.own && a.home != "" {
		profile = a.home
	}
	dir := filepath.Join(a.config.ProfileDir(profile), "logs")
	logx.Prune(dir, "frames_*.jsonl", frameLogsKept-1)
	return filepath.Join(dir, fmt.Sprintf("frames_%s_%d.jsonl", time.Now().Format("20060102-150405"), os.Getpid()))
}

// Number of frame logs kept in the profile's logs folder, including the log for this run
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

// Reads the styles the profile keeps in its styles folder on the server's computer. A file that can't be parsed is skipped with a warning
// in the log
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

// Screen that keeps the window's requests and its profile's styles on the profile the window runs on
const windowScreen = "window"

// Screen that keeps the window's look in line with the settings and keeps the window's kit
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

// Text in a YAML value, for example a profile name or a style name. Any other value is returned unchanged
func text(value string) string {
	var name string
	if yaml.Unmarshal([]byte(value), &name) == nil && name != "" {
		return name
	}
	return strings.TrimSpace(value)
}
