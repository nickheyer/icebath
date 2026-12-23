package server

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Command is the name of the slash command the verbs answer.
const Command = "desktop"

// Usage is how /desktop is called.
const Usage = "[@profile] [status|start|stop [force]|take [reason]|release [force]|shot|install|switch|keep]"

// humanHasControl is ThumbnailReply.suppressed while a human has control.
const humanHasControl = "human_has_control"

// guide is what /desktop help answers.
const guide = "**/desktop**: the agent desktop, a hidden desktop where the agent opens programs and clicks around.\n" +
	"\n" +
	"  `/desktop`, `status`   Its state, where it runs, and the verbs that apply now\n" +
	"  `start`                Start it\n" +
	"  `stop [force]`         Give control back to the agent and stop it, with force even while a human has control\n" +
	"  `take [reason]`        Take control from your icebath client, and the agent pauses its desktop actions until you give it back\n" +
	"  `release [force]`      Give control back to the agent, with force whoever has it\n" +
	"  `shot`                 Save a screenshot, which a chat app gets as a file\n" +
	"  `install`              Install its packages on the server's computer, asking your icebath client for the sudo password\n" +
	"  `switch`, `keep`       Move the sandbox to an image with a desktop, or keep its image without one\n" +
	"\n" +
	"Start with @profile to act on another profile. A verb runs only while /desktop lists it."

// Verbs is what DesktopService and /desktop do with the agent desktop. The RPCs and the slash command share their steps here.
type Verbs struct {
	desktop *botdesktop.Desktop
}

// From is who sent a /desktop verb.
type From struct {
	// Window that sent the verb, the viewer take and release act for. Empty for a call from no window, such as a chat app
	Viewer string
	// One of icebath's own clients sent it, not a chat app or another source
	Own bool
	// The sender is on the server's computer with host scope (server.Here)
	Here bool
	// A chat app sent it, and it gets a screenshot as a file
	Chat bool
	// The sender's chat limits the commands it may send, so only status and shot run
	Limited bool
}

// Run does what /desktop says for cfg's profile. Bare or with status it says the desktop's state, its details and the verbs that apply
// now. With a verb it runs the verb when the verb applies now and from may send it, and refuses it with the reason otherwise.
func (v *Verbs) Run(ctx context.Context, from From, cfg *config.Config, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", slash.Wrong(Command, Usage, strs.Full(err.Error()))
	}
	if len(words) == 0 {
		return v.status(ctx, cfg, from.Viewer)
	}
	verb := strings.ToLower(words[0].Text)
	if slash.Helping(verb) || slash.Asked(words[1:], 0) {
		return guide, nil
	}
	rest := make([]string, len(words)-1)
	for i, word := range words[1:] {
		rest[i] = word.Text
	}
	force := len(rest) == 1 && strings.EqualFold(rest[0], "force")
	switch verb {
	case "status":
		if len(rest) > 0 {
			return "", slash.Wrong(Command, Usage, "/desktop status takes nothing after it.")
		}
		return v.status(ctx, cfg, from.Viewer)
	case botdesktop.ActTake:
	case botdesktop.ActStop, botdesktop.ActRelease:
		if len(rest) > 0 && !force {
			return "", slash.Wrong(Command, Usage, "/desktop "+verb+" takes only force after it.")
		}
	default:
		if !slices.Contains(botdesktop.Acts(), verb) {
			return "", slash.Wrong(Command, Usage, "/desktop has no "+strs.Typed(verb)+". Send /desktop help for its verbs.")
		}
		if len(rest) > 0 {
			return "", slash.Wrong(Command, Usage, "/desktop "+verb+" takes nothing after it.")
		}
	}
	if err := permits(ctx, from, verb, force); err != nil {
		return "", err
	}
	st, err := v.desktop.Status(ctx, cfg)
	if err != nil {
		return "", refusal(err)
	}
	if !st.Applies(verb, from.Viewer, force) {
		return "", inapplicable(verb, st, from.Viewer)
	}
	return v.run(ctx, from, cfg, verb, rest, force)
}

// run does verb, which applies now and which the sender may send, and says what it did.
func (v *Verbs) run(ctx context.Context, from From, cfg *config.Config, verb string, rest []string, force bool) (string, error) {
	switch verb {
	case botdesktop.ActStart:
		if err := v.start(ctx, cfg); err != nil {
			return "", err
		}
		return "The agent desktop is running.", nil
	case botdesktop.ActStop:
		stopped, err := v.stop(ctx, cfg, force)
		switch {
		case err != nil:
			return "", err
		case !stopped:
			return "The agent desktop was not running.", nil
		}
		return "The agent desktop stopped.", nil
	case botdesktop.ActTake:
		if _, err := v.take(cfg, from.Viewer, strings.Join(rest, " ")); err != nil {
			return "", err
		}
		return "You control the agent desktop now, and the agent pauses until you give control back with /desktop release.", nil
	case botdesktop.ActRelease:
		if _, err := v.release(cfg, from.Viewer, force); err != nil {
			return "", err
		}
		return "The agent controls its desktop again.", nil
	case botdesktop.ActShot:
		return v.screenshot(ctx, cfg, from.Chat)
	case botdesktop.ActInstall:
		if _, err := v.installing(cfg, from.Here); err != nil {
			return "", err
		}
		// The install keeps running when the caller leaves, like DesktopService.Install.
		return said(v.install(context.WithoutCancel(ctx), cfg, nil, func(string) {}))
	}
	image, err := v.switchImage(ctx, cfg, verb == botdesktop.ActSwitch)
	switch {
	case err != nil:
		return "", err
	case verb == botdesktop.ActKeep:
		return "The sandbox stays on " + image + ", which has no desktop.", nil
	}
	return "The sandbox moves to " + image + ", which has a desktop, at its next start.", nil
}

// permits refuses a verb from may not send. A chat that limits its commands sends status and shot alone. Take, and release without
// force, act for the sender's window. Install runs for one of icebath's own clients on the server's computer. Install, switch and keep
// need a sender allowed to lower a protection, like DesktopService.Install and DesktopService.Switch.
func permits(ctx context.Context, from From, verb string, force bool) error {
	switch {
	case verb == botdesktop.ActShot:
		return nil
	case from.Limited:
		return errors.New("/desktop " + verb + " changes the agent desktop, which this chat may not do. Send it from your icebath client.")
	case from.Viewer == "" && (verb == botdesktop.ActTake || verb == botdesktop.ActRelease && !force):
		return errors.New("/desktop " + verb + " acts for your icebath client's window, and this call came from no window. " +
			"/desktop release force gives control back from anywhere.")
	case verb == botdesktop.ActInstall && !(from.Own && from.Here):
		return errors.New("/desktop install installs packages on the computer that runs icebath, so it runs only from your icebath " +
			"client on that computer.")
	case verb != botdesktop.ActInstall && verb != botdesktop.ActSwitch && verb != botdesktop.ActKeep:
		return nil
	}
	if why := tools.GuardOf(ctx); why != "" {
		changes := "/desktop " + verb + " changes the sandbox image setting"
		if verb == botdesktop.ActInstall {
			changes = "/desktop install runs the package manager as root on the server's computer"
		}
		return errors.New(changes + ", so it was not run. " + strs.Full(why))
	}
	return server.Demand(ctx, server.CanLower, "/desktop "+verb)
}

// inapplicable refuses verb, which does not apply to st now for viewer, and says the state and the verbs that do.
func inapplicable(verb string, st botdesktop.Status, viewer string) error {
	said := "/desktop " + verb + " does not apply to the agent desktop now. " + st.Said(viewer)
	if acts := st.Actions(viewer); len(acts) > 0 {
		said += " Send " + commands(acts) + " instead."
	}
	return connect.NewError(connect.CodeFailedPrecondition, said)
}

// commands writes verbs as /desktop commands, joined with or.
func commands(verbs []string) string {
	out := make([]string, len(verbs))
	for i, verb := range verbs {
		out[i] = "/" + Command + " " + verb
	}
	return strs.Or(out)
}

// status says cfg's desktop state for viewer, with its details and the verbs that apply now.
func (v *Verbs) status(ctx context.Context, cfg *config.Config, viewer string) (string, error) {
	st, err := v.desktop.Status(ctx, cfg)
	if err != nil {
		return "", refusal(err)
	}
	return described(st, viewer), nil
}

// described says st for viewer: the state, where the desktop runs, its details and the verbs that apply now.
func described(st botdesktop.Status, viewer string) string {
	lines := []string{"**Agent desktop**, profile " + st.Profile + ": " + st.Said(viewer)}
	if runs := st.Runs(); runs != "" {
		lines = append(lines, "- Runs: "+runs)
	}
	if st.Display != "" {
		lines = append(lines, "- Display: "+st.Display)
	}
	if st.Geometry != "" {
		lines = append(lines, "- Size: "+st.Geometry)
	}
	if st.Browser != "" {
		lines = append(lines, "- Browser: "+st.Browser)
	}
	if st.Available >= 0 {
		memory := strs.Size(float64(st.Available)*1024*1024) + " free"
		if st.Limit > 0 {
			memory += " out of " + strs.Size(float64(st.Limit)*1024*1024)
		}
		lines = append(lines, "- Memory: "+memory)
	}
	if len(st.Missing) > 0 {
		lines = append(lines, "- Missing: "+strs.And(st.Missing))
	}
	if st.Install != "" {
		lines = append(lines, "- Install command: "+st.Install)
	}
	if sw := st.Switch; sw != nil {
		lines = append(lines, "- Pending image switch: "+sw.Current+" to "+sw.Target+", for "+strs.Count(len(sw.Sandboxes), "sandbox"))
	}
	if st.Blocker != "" && !st.Running && !st.Nowhere {
		lines = append(lines, "- Blocked: "+strs.Full(st.Blocker))
	}
	if acts := st.Actions(viewer); len(acts) > 0 {
		lines = append(lines, "Send "+commands(acts)+".")
	}
	return strings.Join(lines, "\n")
}

// state returns cfg's desktop state for viewer in DesktopService's message.
func (v *Verbs) state(ctx context.Context, cfg *config.Config, viewer string) (*botdesktopv1.Screen, error) {
	st, err := v.desktop.Status(ctx, cfg)
	if err != nil {
		return nil, refusal(err)
	}
	return shown(st, viewer), nil
}

// start starts cfg's desktop unless it runs already.
func (v *Verbs) start(ctx context.Context, cfg *config.Config) error {
	if _, err := v.desktop.Start(ctx, cfg, botdesktop.DefaultWait); err != nil {
		return refusal(err)
	}
	return nil
}

// stop gives control back to the agent and stops cfg's desktop, and reports whether a running desktop stopped. While a human has
// control it refuses, unless force is set.
func (v *Verbs) stop(ctx context.Context, cfg *config.Config, force bool) (bool, error) {
	l, err := v.desktop.Release(cfg, botdesktop.Handback{Unless: !force})
	if err != nil {
		return false, err
	}
	if l.Holder == botdesktop.Human {
		return false, connect.NewError(connect.CodePermissionDenied, "A human has control of the agent desktop, so it was not stopped. "+
			"Stop it with force to end their work.")
	}
	stopped, err := v.desktop.Stop(ctx, cfg, nil)
	if err != nil {
		return false, refusal(err)
	}
	return stopped, nil
}

// shot saves a screenshot of cfg's running desktop in the profile's image cache, and returns where it went and its JPEG bytes, both
// empty when the desktop is not running. withheld is true while a human has control, when nothing is captured.
func (v *Verbs) shot(ctx context.Context, cfg *config.Config) (path string, data []byte, withheld bool, err error) {
	before := v.desktop.Lease(cfg)
	if before.Holder == botdesktop.Human {
		return "", nil, true, nil
	}
	data, err = v.desktop.Thumbnail(ctx, cfg, botdesktop.ThumbWidth, botdesktop.ThumbHeight, botdesktop.ThumbQuality)
	if err != nil {
		return "", nil, false, refusal(err)
	}
	// Control that changed while the capture ran drops it, since a human may have typed a credential meanwhile.
	if v.desktop.Epoch(cfg) != before.Epoch {
		return "", nil, true, nil
	}
	if len(data) == 0 {
		return "", nil, false, nil
	}
	path = filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "images", "img_"+strs.Random(6)+".jpg")
	if err := fsx.Write(path, data, 0o600); err != nil {
		return "", nil, false, err
	}
	return path, data, false, nil
}

// screenshot saves a screenshot of cfg's desktop and says where it went. A chat app gets the file with the answer.
func (v *Verbs) screenshot(ctx context.Context, cfg *config.Config, chat bool) (string, error) {
	path, _, withheld, err := v.shot(ctx, cfg)
	switch {
	case err != nil:
		return "", err
	case withheld:
		return "", errors.New("A human has control of the agent desktop, so screenshots wait until control returns.")
	case path == "":
		return "", errors.New("The agent desktop is not running. Start it with /desktop start.")
	}
	answer := "Saved a screenshot of the agent desktop to " + path + "."
	if chat {
		answer += "\nMEDIA:" + tagged(path)
	}
	return answer, nil
}

// tagged writes path the way a MEDIA line takes it: quoted when it holds a blank.
func tagged(path string) string {
	if !strings.ContainsAny(path, " \t") {
		return path
	}
	for _, mark := range []string{`"`, "'", "`"} {
		if !strings.Contains(path, mark) {
			return mark + path + mark
		}
	}
	return `"` + path + `"`
}

// take gives viewer control of cfg's desktop, with reason shown to the agent.
func (v *Verbs) take(cfg *config.Config, viewer, reason string) (botdesktop.Lease, error) {
	if viewer == "" {
		return botdesktop.Lease{}, connect.NewError(connect.CodeInvalidArgument, "Taking control of the agent desktop needs a viewer ID, "+
			"or a call from a window that sends Icebath-Window.")
	}
	l, err := v.desktop.Take(cfg, viewer, reason)
	if err != nil {
		return botdesktop.Lease{}, refusal(err)
	}
	return l, nil
}

// release gives control of cfg's desktop back to the agent for viewer, which must have it, or for whoever has it when force is set.
func (v *Verbs) release(cfg *config.Config, viewer string, force bool) (botdesktop.Lease, error) {
	h := botdesktop.Handback{}
	if !force {
		if viewer == "" {
			return botdesktop.Lease{}, connect.NewError(connect.CodeInvalidArgument, "Giving control back needs the viewer that has it, "+
				"or force.")
		}
		h.Viewer = viewer
	}
	l, err := v.desktop.Release(cfg, h)
	if err != nil {
		return botdesktop.Lease{}, err
	}
	if l.Holder == botdesktop.Human {
		return botdesktop.Lease{}, connect.NewError(connect.CodePermissionDenied, "Another viewer has control of the agent desktop. "+
			"Give it back with force, or take control yourself.")
	}
	return l, nil
}

// installing checks that cfg's desktop packages may be installed now and claims the profile's install lock, and returns the install
// command. here is a caller on the server's computer with host scope (server.Here), the only caller that installs them. A hosted
// profile, a desktop in a sandbox and a computer without a known package manager install nothing.
func (v *Verbs) installing(cfg *config.Config, here bool) (string, error) {
	if !here {
		return "", connect.NewError(connect.CodePermissionDenied, "The agent desktop packages install only from a client on the computer "+
			"that runs icebath.")
	}
	if tools.HostedProfile(cfg) {
		return "", connect.NewError(connect.CodePermissionDenied, "A hosted profile cannot install the agent desktop packages on the "+
			"server's computer.")
	}
	if !botdesktop.Supported() {
		return "", refusal(errors.New("The agent desktop runs only on Linux."))
	}
	if v.desktop.InSandbox(cfg) {
		return "", refusal(errors.New("This profile's agent desktop runs in the agent's command sandbox, so nothing needs installing on " +
			"the server's computer. Use a sandbox image with desktop support, such as the image icebath builds."))
	}
	command := botdesktop.InstallCommand()
	if command == "" {
		return "", refusal(errors.New("No supported package manager was found. The agent desktop installs with apt-get, dnf or pacman."))
	}
	if err := v.desktop.Claim(cfg); err != nil {
		return "", refusal(err)
	}
	return command, nil
}

// install runs the install of cfg's desktop packages that installing claimed, with password and line as botdesktop.Desktop.Install
// takes them, and folds an install that could not run into its outcome.
func (v *Verbs) install(ctx context.Context, cfg *config.Config, password func() (string, error), line func(string)) botdesktop.Installed {
	installed, err := v.desktop.Install(ctx, cfg, true, password, line)
	if err != nil {
		return botdesktop.Installed{Code: 1, Reason: strs.Full(err.Error())}
	}
	return installed
}

// said says how an install ended: a success or a cancel as the answer, and a failure as the error, naming the file that keeps the whole
// output.
func said(installed botdesktop.Installed) (string, error) {
	switch installed.Code {
	case 0:
		return "The agent desktop dependencies are installed. Start the desktop with /desktop start.", nil
	case botdesktop.Cancelled:
		return cmp.Or(installed.Reason, "The install was cancelled."), nil
	}
	failed := cmp.Or(installed.Reason, "The install failed with exit code "+strconv.Itoa(installed.Code)+".")
	if installed.Log != "" {
		failed += " The full output is in " + installed.Log + "."
	}
	return "", errors.New(failed)
}

// switchImage moves cfg's sandbox to the image with a desktop, or keeps its image when approve is false, and returns the image the
// sandbox uses from its next start.
func (v *Verbs) switchImage(ctx context.Context, cfg *config.Config, approve bool) (string, error) {
	image, err := v.desktop.SwitchImage(ctx, cfg, approve)
	if err != nil {
		return "", refusal(err)
	}
	return image, nil
}
