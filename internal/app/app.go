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
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/harness"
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

// Close closes registrants that hold external resources (such as audio devices) in reverse registration order.
func (r *Registry) Close() error {
	return r.registrants.Close()
}

type App struct {
	Registry
	// Harness host providing window, profile, device, and timeout helpers, or nil before Seat.
	host harness.Host
	// Local harness capabilities when running inside the local process harness, or nil when remote-only. Guarded by mu.
	local harness.LocalHost
	// Local persistence paths wired by the host process for layouts, backgrounds, graphics, and frame logs. Guarded by mu.
	localDir       string
	profileDir     func(name string) string
	startupProfile func() string
	// Only an in-process server pauses and exits with this window.
	own bool
	// The server runs on another computer, so path fields it reads complete nothing from this computer's files (elsewhere.go).
	away bool
	// Initial profile, server URL, and launch folder used for layout persistence keys.
	home, started, folder string
	// Tracks whether Server has been called.
	named bool
	// Window layout preserved across a reconnect, and the cards that live on with it by card key, guarded by mu.
	carried *wm.Layout
	panes   map[string]wm.Card
	// One-slot turn that consent prompts for this computer take in the order they arrive, made on first use and guarded by mu.
	consenting chan struct{}
	// Reports whether switching to profile requires connecting to a different server. Guarded by mu.
	connecting func(ctx context.Context, profile string) bool
	// Active TUI kit, run context, cancel cause, and queued pre-kit reconnect while running, guarded by mu.
	mu               sync.Mutex
	kit              *tui.Kit
	runCtx           context.Context
	end              context.CancelCauseFunc
	pendingReconnect *Reconnect
	// Pending timed-out RPC calls awaiting user retry confirmation (see unanswered.go).
	asking sync.Mutex
	asked  []chan bool
	// Startup notices queued before the TUI opens, guarded by mu.
	saying []string
	// Fallback state when running locally because the profile's configured remote server was unreachable. Guarded by mu.
	fell fallback
	// Returns a refusal reason if switching away from the local server is unsafe, or empty when allowed. Guarded by mu.
	refusing func(profile, backend, then string) string
	// Control of how this computer is offered to a remote agent, or nil. Guarded by mu.
	computer DeviceControl
	// resume is the pane's OSC 7577 token claimed at startup.
	resume string
	// tipping shows a startup tip, read from the Feature tips setting at each run.
	tipping bool
}

// SetLocalDirs provides local persistence paths for window layouts, backgrounds, graphics reports, and frame logs.
func (a *App) SetLocalDirs(dir string, profileDir func(name string) string, startupProfile func() string) {
	a.mu.Lock()
	a.localDir = dir
	a.profileDir = profileDir
	a.startupProfile = startupProfile
	a.mu.Unlock()
}

// Refusing sets a callback checked before moving the window to another server.
func (a *App) Refusing(refusing func(profile, backend, then string) string) {
	a.mu.Lock()
	a.refusing = refusing
	a.mu.Unlock()
}

// CheckSwitch reports why switching profile or server is currently unsafe, or returns empty when switching is allowed.
func (a *App) CheckSwitch(ctx context.Context, profile, backend, then string) string {
	a.mu.Lock()
	local := a.local
	refusing := a.refusing
	a.mu.Unlock()
	if local != nil {
		if ctx == nil {
			ctx = a.runContext()
		}
		block, err := local.CheckSwitch(ctx, profile, backend)
		if err != nil {
			return err.Error()
		}
		return block.Summary(then)
	}
	if refusing != nil {
		return refusing(profile, backend, then)
	}
	return ""
}

// fallback tracks a profile's unreachable remote server while running on the local server.
type fallback struct {
	address string
	answers bool
	move    func(shown []tui.Shown) error
}

// RejoinCommand moves the terminal back to its profile's remote server once it recovers.
const RejoinCommand = "server.rejoin"

// Screen ID for RejoinCommand.
const rejoinScreen = "rejoin"

// FellBack records that the terminal fell back to its local server because address was unreachable.
// An empty address clears the fallback state.
func (a *App) FellBack(address string, move func(shown []tui.Shown) error) {
	a.mu.Lock()
	a.fell = fallback{address: address, move: move}
	kit := a.kit
	a.mu.Unlock()
	a.restatus(kit)
}

// Answers marks the fallback remote server as reachable again so the status bar offers to rejoin.
func (a *App) Answers() {
	a.mu.Lock()
	a.fell.answers = a.fell.address != ""
	kit := a.kit
	a.mu.Unlock()
	a.restatus(kit)
}

// restatus refreshes the status bar on the TUI event loop.
func (a *App) restatus(kit *tui.Kit) {
	if kit != nil {
		kit.Apply(func() tea.Cmd {
			kit.Restatus()
			return nil
		})
	}
}

// report populates the status bar notice when the fallback remote server is reachable again.
func (a *App) report(status *wm.Status) {
	a.mu.Lock()
	fell := a.fell
	a.mu.Unlock()
	if fell.answers && status.Notice.Text == "" {
		status.Notice = wm.Notice{Text: "The server at " + fell.address + " is responding again.", Signal: wm.Fresh, Action: RejoinCommand}
	}
}

// rejoin executes the fallback move callback asynchronously and toasts any refusal error.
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

// Say displays a warning toast immediately if running, or queues it until the app starts.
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

// Display duration for Say toast notices.
const sayLife = 12 * time.Second

// Reconnect is returned as the Run error when the terminal must reconnect to another profile's server.
type Reconnect struct {
	Profile string
}

func (r *Reconnect) Error() string {
	return "reconnecting for profile " + r.Profile
}

// Server keeps one layout per local profile even when another process hosts it.
func (a *App) Server(reach harness.Reach) {
	a.own, a.away = reach.Server == "", elsewhere(reach)
	if !a.named {
		a.named, a.home = true, reach.Profile
		if !reach.Local {
			a.started = reach.Server
		}
	}
}

// Connecting sets a callback reporting whether switching to a profile requires reconnecting to another server.
func (a *App) Connecting(connecting func(ctx context.Context, profile string) bool) {
	a.mu.Lock()
	a.connecting = connecting
	a.mu.Unlock()
}

// Reconnect stops the running app with a *Reconnect cause while preserving the current window layout.
func (a *App) Reconnect(profile string) {
	r := &Reconnect{Profile: profile}
	a.mu.Lock()
	kit, end := a.kit, a.end
	if kit == nil {
		if end == nil {
			a.pendingReconnect = r
		} else {
			end(r)
		}
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	kit.Apply(func() tea.Cmd {
		if end == nil {
			// No run is there to end, so the window stays and keeps its cards: only the layout is carried.
			a.carry(kit.WM.Layout(), nil)
			return nil
		}
		a.carry(kit.WM.Layout(), kit.Carry())
		end(r)
		return nil
	})
}

// Shed asks active UI cards to evict cached renders under memory pressure.
func (a *App) Shed(all bool) {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit != nil && kit.Env.Send != nil {
		kit.Env.Send(cards.ShedMsg{All: all})
	}
}

// Seat attaches the harness host and wires RPC timeout, server-restart, refusal, reconnect, and device-offering hooks.
func (a *App) Seat(host harness.Host) {
	local, _ := harness.AsLocalHost(host)
	a.mu.Lock()
	a.host = host
	a.local = local
	if host != nil && a.resume == "" {
		a.resume = host.ResumeToken()
	}
	a.mu.Unlock()
	if host == nil {
		a.Offering(nil)
		a.Refusing(nil)
		a.Connecting(nil)
		return
	}
	host.Waits(a.RequestWait, a.Unanswered)
	// A session open the server refused because it restarts waits for the server that takes over, and the person hears it once.
	host.Restarting(func() { a.Say("icebath is restarting. The session opens once it is back.") })
	a.Offering(host)
	if local != nil {
		a.Refusing(func(profile, backend, then string) string {
			return a.CheckSwitch(a.runContext(), profile, backend, then)
		})
		a.Connecting(local.NeedsRejoin)
		return
	}
	a.Refusing(nil)
	a.Connecting(nil)
}

func (a *App) dir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.localDir
}

func (a *App) localProfileDir(name string) string {
	a.mu.Lock()
	fn := a.profileDir
	a.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn(name)
}

func (a *App) initialProfile() string {
	a.mu.Lock()
	fn := a.startupProfile
	a.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn()
}

func (a *App) runContext() context.Context {
	a.mu.Lock()
	ctx := a.runCtx
	a.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (a *App) hostProfile() string {
	if a.host == nil {
		return ""
	}
	return a.host.Profile()
}

// Speak sets the UI/response language for subsequent window requests.
func (a *App) Speak(id string) {
	if a.host != nil {
		a.host.SetLanguage(id)
	}
}

// New creates an App.
func New() *App {
	return &App{}
}

// runWindow runs the TUI window (overridden in tests).
var runWindow = tui.Run

// Run runs the TUI until quit or reconnect, then closes all registrants.
func (a *App) Run(ctx context.Context, conn *connect.Client) (err error) {
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	defer func() {
		if again, ok := context.Cause(ctx).(*Reconnect); ok {
			if _, already := errors.AsType[*Reconnect](err); !already {
				err = again
			}
		}
	}()
	a.mu.Lock()
	a.runCtx = ctx
	a.end = end
	if pending := a.pendingReconnect; pending != nil {
		a.pendingReconnect = nil
		end(pending)
	}
	a.mu.Unlock()
	settings := configv1connect.NewConfigServiceClient(conn)
	// Read resolved values rather than display strings with unexpanded variable references.
	get := func(key string) (string, error) { return Used(ctx, settings, key, "") }
	screens := a.Screens(conn)
	styles := appv1connect.NewAppServiceClient(conn)
	// Cancels the stream that keeps the window's profile styles current; only touched on the UI loop.
	var unstyle context.CancelFunc
	// Content tag of the profile styles loaded before the window opened, so the style stream skips an unchanged first answer.
	var tagged string
	// Internal screen capturing the TUI kit, draining queued startup notices, following profile styles and terminal resume, and
	// loading tips.
	screens = append(screens, tui.Screen{ID: lookScreen, Start: func(kit *tui.Kit) tea.Cmd {
		a.mu.Lock()
		a.kit = kit
		saying := a.saying
		a.saying = nil
		refusing := a.refusing
		a.mu.Unlock()
		// Register fallback status bar reporting and server-switch refusal checks.
		kit.Report(a.report)
		kit.SetRefusing(refusing)
		unstyle = watchStyles(kit, styles, "", tagged)
		cmds := []tea.Cmd{loadTips(kit, styles, a.tipping)}
		for _, text := range saying {
			cmds = append(cmds, kit.WM.Toast(text, wm.Warn, sayLife))
		}
		return tea.Batch(cmds...)
	}, Follows: map[string]func(*tui.Kit, string) tea.Cmd{
		// Clear the terminal's resume record when the person turns terminal resume off, and report it again when they turn it on.
		appconfig.TerminalResume: func(kit *tui.Kit, value string) tea.Cmd { return kit.Resumable(On(value)) },
	}}, a.againScreen(), tui.Screen{ID: rejoinScreen, Command: RejoinCommand, Group: tui.GroupApp, Title: "Profile server",
		// Only offer rejoin when running on the local fallback server.
		Ready: func(*tui.Kit) bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.fell.address != ""
		},
		Open: func(kit *tui.Kit, _ string) tea.Cmd { return a.rejoin(kit) }})
	// Clear kit/end on exit so any subsequent Say call queues notices for the next run.
	defer func() {
		a.mu.Lock()
		a.kit, a.runCtx, a.end = nil, nil, nil
		a.mu.Unlock()
	}()
	if a.host != nil {
		host := a.host
		profiles := profilev1connect.NewProfileServiceClient(conn)
		// Cancellation handles for the active profile's attendance and settings-watch streams.
		var leave, unwatch context.CancelFunc
		screens = append(screens, tui.Screen{ID: windowScreen, Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			// Handle profile switches by reconnecting if on a remote server, or updating attendance, settings watch, and styles.
			profileconfig.Active: func(kit *tui.Kit, value string) tea.Cmd {
				name := text(value)
				switched := name != host.Profile()
				if name == "" || !switched && leave != nil {
					return nil
				}
				a.mu.Lock()
				connecting := a.connecting
				a.mu.Unlock()
				if switched && connecting != nil && connecting(kit.Env.Ctx, name) {
					a.carry(kit.WM.Layout(), kit.Carry())
					end(&Reconnect{Profile: name})
					return nil
				}
				// Start attendance and settings-watch streams for the active profile.
				if leave != nil {
					leave()
				}
				if unwatch != nil {
					unwatch()
				}
				leave = attend(kit, profiles, host.Profile, name)
				unwatch = watchSettings(kit, settings, tui.Followed(kit.Screens()), name)
				if !switched {
					return nil
				}
				host.UseProfile(name)
				// Update the OS process title to reflect the active profile.
				proc.Retitle(proc.Title{Profile: name})
				// Follow the new profile's styles, and tell the terminal the command that reopens this profile.
				if unstyle != nil {
					unstyle()
				}
				unstyle = watchStyles(kit, styles, name, "")
				return kit.ReportResume()
			},
		}})
	}
	defer func() { err = errors.Join(err, a.Close()) }()
	options := tui.Options{Settings: map[string]string{}, Read: get, Shown: Shown, ShellEnv: a.shellEnv}
	// Report which sessions the window shows and how long the person has been idle, for the server's attention logic.
	options.Presence = present(ctx, conn)
	// Let a terminal that supports the Program Resume Protocol reopen the window; the look screen follows the setting that turns it off.
	options.ResumeToken, options.Resume = a.resume, a.resumeCommand
	tipping, err := get(appconfig.Tips)
	if err != nil {
		return err
	}
	a.tipping = On(tipping)
	// Seed initial frame background from the previous run and persist updates.
	options.Background, options.Remember = a.background(), a.rememberBackground
	// Persist terminal graphics capabilities for doctor and status reports.
	options.Graphics = a.rememberGraphics
	// Tell suspend handlers whether replies stay attached to this process's local server.
	options.Own = a.own
	// Tell server-backed path inputs whether the server shares this machine's filesystem.
	options.Elsewhere = a.away
	// Pass the launch working folder so new sessions and layout restoration stay scoped to it.
	a.folder = launch.Folder(ctx)
	options.Directory = a.folder
	// Pass the active window profile to screens as transient runtime state rather than a stored setting.
	options.Settings[profileconfig.Active] = strconv.Quote(cmp.Or(a.hostProfile(), a.home, a.initialProfile(), profile.Default))
	if err := started(get, &options); err != nil {
		return err
	}
	if options.FrameLog && options.FrameLogFile == "" {
		options.FrameLogFile = a.frameLog()
	}
	// Restore the layout carried from a reconnect, or load the saved layout (keeping only preferences when Reopen windows is off).
	reopen, err := get(appconfig.Reopen)
	if err != nil {
		return err
	}
	carried, panes := a.takeCarried()
	// The window takes ownership of carried cards once it starts. On earlier errors, discard them.
	handed := false
	defer func() {
		if !handed {
			tui.Discard(panes)
		}
	}()
	if carried != nil {
		options.Layout, options.Carried = carried, panes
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
	var looks []theme.Theme
	looks, tagged = profileStyles(ctx, styles)
	options.Styles = map[string][]theme.Theme{stylesSource: looks}
	handed = true
	if err = runWindow(ctx, screens, options); err != nil {
		return err
	}
	// Skip parting output when exiting to reconnect.
	if again, ok := context.Cause(ctx).(*Reconnect); ok {
		return again
	}
	// Print theme goodbye line and registrant parting summary after restoring the terminal.
	a.part(ctx, settings, os.Stdout)
	return nil
}

// Used returns the resolved JSON value for key in profile (defaulting to the window's profile when empty), or "null" if unset.
func Used(ctx context.Context, settings configv1connect.ConfigServiceClient, key, profile string) (string, error) {
	response, err := settings.Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil {
		return "", fmt.Errorf("failed to read setting %s: %w", key, err)
	}
	if !response.GetFound() {
		return "null", nil
	}
	return response.GetJson(), nil
}

// Shown reports whether a display value contains unexpanded ${VAR} references or masked secrets and must be re-fetched via Used.
func Shown(value string) bool {
	return config.Referencing(value) || strings.Contains(value, config.Hidden)
}

// On parses a YAML/JSON boolean or boolean string from Used.
func On(value string) bool {
	var held any
	yaml.Unmarshal([]byte(value), &held)
	return cast.ToBool(held)
}

// started loads startup TUI options from config values returned by get.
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
			return fmt.Errorf("invalid value for setting %s: %w", key, err)
		}
	}
	options.FrameRate, options.FrameLog = cast.ToBool(readout), cast.ToBool(logged)
	// In Termux layout mode, leave mouse handling to Termux so taps open its soft keyboard.
	if cast.ToBool(termux) && proc.Termux() {
		options.Mouse = display.MouseOff
	}
	length, ok := config.Length(floor, time.Millisecond)
	if !ok {
		return fmt.Errorf("invalid duration for setting %s: %v", appconfig.FrameLogFloor, floor)
	}
	options.FrameLogFloor = length
	return nil
}

// frameLog returns a new frame log path under the start profile's logs folder and prunes older frame logs.
func (a *App) frameLog() string {
	name := a.initialProfile()
	if a.started == "" && a.home != "" {
		name = a.home
	}
	if name == "" {
		name = profile.Default
	}
	profileDir := a.localProfileDir(name)
	if profileDir == "" {
		return ""
	}
	dir := filepath.Join(profileDir, "logs")
	logx.Prune(dir, "frames_*.jsonl", frameLogsKept-1)
	return filepath.Join(dir, fmt.Sprintf("frames_%s_%d.jsonl", time.Now().Format("20060102-150405"), os.Getpid()))
}

// Maximum number of frame log files retained per profile.
const frameLogsKept = 10

// shellEnv returns environment variables for terminal shells so child icebath processes target the same config and active profile.
func (a *App) shellEnv() []string {
	a.mu.Lock()
	local := a.local
	a.mu.Unlock()
	if local == nil {
		return nil
	}
	return local.ShellEnv("")
}

// Theme source identifier for custom profile styles.
const stylesSource = "profile"

// Screen IDs for window profile tracking and style synchronization.
const windowScreen = "window"
const lookScreen = "look"

// Backoff bounds for reconnecting profile attendance and settings-watch streams.
const (
	attendPause     = time.Second
	attendPauseMost = server.AttendPauseMost
)

// attend keeps the window registered on the active profile and switches the window on profile rename or deletion.
func attend(kit *tui.Kit, profiles profilev1connect.ProfileServiceClient, activeProfile func() string, name string) context.CancelFunc {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	// Switch the active profile on the TUI loop if the window is still on name.
	follow := func(to, said string, level wm.Level) {
		kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil || activeProfile() != name {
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
						follow(change.Renamed, "Profile renamed to "+change.Renamed+".", wm.Info)
					case *profilev1.AttendResponse_Deleted:
						fallback := cmp.Or(told.GetFallback(), profile.Default)
						follow(fallback, "Profile "+name+" was deleted. Switched to the default profile.", wm.Warn)
					}
				}
				stream.Close()
				// Reset backoff if the stream remained open longer than the current pause.
				if time.Since(opened) > pause {
					pause = attendPause
				}
			}
			if ctx.Err() != nil {
				return
			}
			if connect.CodeOf(err) == connect.CodeNotFound {
				follow(profile.Default, "Profile "+name+" was not found; switched to the default profile.", wm.Warn)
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

// watchSettings streams config changes for keys followed by screens and dispatches updates to the TUI.
func watchSettings(kit *tui.Kit, settings configv1connect.ConfigServiceClient, followed []string, profile string) context.CancelFunc {
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	// Exclude the transient window profile key from server watches.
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
			// Exit on cancellation or if the server does not implement Watch.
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

// text unquotes a YAML string setting value, or returns trimmed input on non-string values.
func text(value string) string {
	var name string
	if yaml.Unmarshal([]byte(value), &name) == nil && name != "" {
		return name
	}
	return strings.TrimSpace(value)
}
