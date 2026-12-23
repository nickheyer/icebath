package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs is what GatewayService and /chatapps share: the chat apps of a profile in the order a person reads them, and turning one on or
// off, reconnecting it and fixing it, each refused with a sentence that says why when it cannot be done.
type Verbs struct {
	config  *config.Config
	gateway host
	// programs installs the program a chat app needs when it is fixed, as PackageService.Install does.
	programs installing
}

// installing is the package host a Fix installs a chat app's program through.
type installing interface {
	Install(ctx context.Context, cfg *config.Config, a packages.InstallArgs, r packages.Reporter) (bool, error)
	Failed(err error) (string, bool)
}

// From is who sent a /chatapps verb.
type From struct {
	// Own is set for a person at one of icebath's own clients, with no chat sender behind the command.
	Own bool
	// Guard says why the sender may not lower a protection (tools.GuardOf), empty when it may.
	Guard string
	// Restricted is set for a chat sender whose chat app allows only some commands.
	Restricted bool
}

// refused is a verb's refusal: a whole sentence, and the Connect code the RPC answers it with.
type refused struct {
	code connect.Code
	said string
}

func (r *refused) Error() string { return r.said }

// refuse returns a refusal with code and the sentence format makes of args.
func refuse(code connect.Code, format string, args ...any) error {
	return &refused{code: code, said: fmt.Sprintf(format, args...)}
}

// answer turns a verb's error into what the RPC answers: a refusal keeps its code, and any other error is internal.
func answer(err error) error {
	if r, ok := errors.AsType[*refused](err); ok {
		return connect.NewError(r.code, r.said)
	}
	return err
}

// Apps returns the chat apps of cfg's profile in the order a person reads them, each with its short status, whether it needs the
// person and what can be done with it, and how many are connected and turned on.
func (v *Verbs) Apps(cfg *config.Config) *gatewayv1.ListResponse {
	apps, _ := v.apps(cfg)
	return ordered(apps)
}

// apps describes every chat app of cfg's profile in the gateway's order, with the statuses they were built from.
func (v *Verbs) apps(cfg *config.Config) ([]*gatewayv1.App, []gateway.Status) {
	statuses := v.gateway.Statuses(cfg.Profile())
	controls, controlled := controlsOf(v.gateway)
	apps := make([]*gatewayv1.App, 0, len(statuses))
	for _, status := range statuses {
		app := appOf(cfg, status)
		if controlled {
			app.Paused, _ = controls.Paused(cfg.Profile(), status.Platform.Name)
		}
		judged(cfg, app)
		apps = append(apps, app)
	}
	return apps, statuses
}

// due returns when the listing of cfg's profile next changes with no event: the moment a failing app passes the reconnect alert time.
// It is the zero time when no listed app is waiting for that.
func (v *Verbs) due(cfg *config.Config) time.Time {
	return due(cfg, v.gateway.Statuses(cfg.Profile()))
}

// find returns the chat app named name of cfg's profile, as the listing describes it.
func (v *Verbs) find(cfg *config.Config, name string) (gateway.Platform, *gatewayv1.App, gateway.Status, error) {
	platform, ok := v.gateway.Platform(cfg, name)
	if !ok {
		return gateway.Platform{}, nil, gateway.Status{}, refuse(connect.CodeNotFound, "Unknown chat app %s. /chatapps lists them.",
			strs.Typed(strings.TrimSpace(name)))
	}
	apps, statuses := v.apps(cfg)
	for i, app := range apps {
		if app.GetName() == platform.Name {
			return platform, app, statuses[i], nil
		}
	}
	// A registered app always has a status, so this is a platform the profile no longer lists.
	return gateway.Platform{}, nil, gateway.Status{}, refuse(connect.CodeNotFound, "Unknown chat app %s. /chatapps lists them.",
		strs.Typed(strings.TrimSpace(name)))
}

// Turn turns the chat app named name on or off in cfg's profile, keeping its settings, and applies the change at once. Turning on an
// app that misses required settings is refused with a sentence naming its settings section.
func (v *Verbs) Turn(cfg *config.Config, name string, on bool) (gateway.Platform, error) {
	platform, ok := v.gateway.Platform(cfg, name)
	if !ok {
		return gateway.Platform{}, refuse(connect.CodeNotFound, "Unknown chat app %s. /chatapps lists them.", strs.Typed(strings.TrimSpace(name)))
	}
	if on && platform.Ready != nil && !platform.Ready(cfg) {
		return platform, refuse(connect.CodeFailedPrecondition, "%s is missing required settings. Fill them in with /settings %s, then turn it on.",
			platform.Title, gatewayconfig.Platform(platform.Name))
	}
	if err := cfg.Set(gatewayconfig.Enabled(platform.Name), on); err != nil {
		return platform, refuse(connect.CodeInvalidArgument, "%s", strs.Full(err.Error()))
	}
	// Apply the connection state change immediately instead of waiting for the next poll.
	v.gateway.Keep()
	return platform, nil
}

// Reconnect drops and opens again the connection of the chat app named name in cfg's profile. An app turned off or missing required
// settings is refused with what to do about it.
func (v *Verbs) Reconnect(cfg *config.Config, name string) (gateway.Platform, error) {
	platform, ok := v.gateway.Platform(cfg, name)
	if !ok {
		return gateway.Platform{}, refuse(connect.CodeNotFound, "Unknown chat app %s. /chatapps lists them.", strs.Typed(strings.TrimSpace(name)))
	}
	return platform, v.reconnect(cfg, platform)
}

// reconnect drops and opens again the connection of platform in cfg's profile.
func (v *Verbs) reconnect(cfg *config.Config, platform gateway.Platform) error {
	if why := gateway.Unready(cfg, platform); why != "" {
		return refuse(connect.CodeFailedPrecondition, "%s", why)
	}
	// Keep the gateway's sentence, so the person sees why the reconnect was refused.
	if err := v.gateway.Reconnect(cfg.Profile(), platform.Name); err != nil {
		return refuse(connect.CodeFailedPrecondition, "%s", strs.Full(err.Error()))
	}
	return nil
}

// Fix applies what the state of the chat app named name asks for, then reconnects it: it installs the program the app needs,
// handing each progress line of the install to progress, or turns on the setting its remedy names. It reconnects only when the install
// or the write succeeded, and says what it did. consented says the person agreed to the consent text of the remedy's setting.
func (v *Verbs) Fix(ctx context.Context, cfg *config.Config, name string, consented bool, progress func(line string)) (string, error) {
	platform, app, status, err := v.find(cfg, name)
	if err != nil {
		return "", err
	}
	if why := gateway.Unready(cfg, platform); why != "" {
		return "", refuse(connect.CodeFailedPrecondition, "%s", why)
	}
	switch {
	case !fixable(app):
		return "", refuse(connect.CodeFailedPrecondition, "%s has nothing to fix.", platform.Title)
	case status.Needs != "":
		return v.install(ctx, cfg, platform, status.Needs, progress)
	}
	return v.remedy(cfg, platform, *status.Remedy, consented)
}

// install installs program for platform and reconnects platform once the install succeeded.
func (v *Verbs) install(ctx context.Context, cfg *config.Config, platform gateway.Platform, program string,
	progress func(line string)) (string, error) {
	progress("Installing " + program + " for " + platform.Title + ".")
	installed, err := v.programs.Install(ctx, cfg, packages.InstallArgs{Names: []string{program}}, relay{progress: progress})
	if err != nil {
		said, known := v.programs.Failed(err)
		if !known {
			said = strs.Full(err.Error())
		}
		return "", refuse(connect.CodeFailedPrecondition, "%s %s was not reconnected.", said, platform.Title)
	}
	if !installed {
		return "", refuse(connect.CodeFailedPrecondition, "%s was not installed, so %s was not reconnected. The lines before this one say why.",
			program, platform.Title)
	}
	if err := v.reconnect(cfg, platform); err != nil {
		return "", err
	}
	return program + " is installed, and " + platform.Title + " is reconnecting.", nil
}

// remedy turns on the setting remedy names for platform, as ConfigService.Set would write it, and reconnects platform.
func (v *Verbs) remedy(cfg *config.Config, platform gateway.Platform, remedy gateway.Remedy, consented bool) (string, error) {
	_, setting, ok := cfg.Setting(remedy.Key)
	switch {
	case !ok:
		return "", refuse(connect.CodeFailedPrecondition, "The fix of %s turns on %s, which is not a setting of this profile.", platform.Title,
			remedy.Key)
	case setting.Kind() != config.Toggle:
		return "", refuse(connect.CodeFailedPrecondition, "The fix of %s names %s, which is not a setting that turns on.", platform.Title,
			remedy.Key)
	case setting.Custom:
		return "", refuse(connect.CodeFailedPrecondition, "The fix of %s names %s, which only its own service writes.", platform.Title,
			remedy.Key)
	case setting.Consent != "" && !consented:
		return "", refuse(connect.CodeFailedPrecondition, "%s Confirm to turn it on.", strs.Full(setting.Consent))
	}
	if err := cfg.Refused(remedy.Key, true); err != nil {
		return "", refuse(connect.CodeFailedPrecondition, "%s", strs.Full(err.Error()))
	}
	if err := cfg.Set(remedy.Key, true); err != nil {
		return "", refuse(connect.CodeFailedPrecondition, "%s", strs.Full(err.Error()))
	}
	if err := v.reconnect(cfg, platform); err != nil {
		return "", err
	}
	return strs.Capital(setting.Title) + " (" + remedy.Key + ") is on, and " + platform.Title + " is reconnecting.", nil
}

// relay hands each line of a package job to progress. It takes no ephemeral status, so the job reports its progress as lines.
type relay struct {
	progress func(line string)
}

func (r relay) Line(text string, _ packages.Tone) {
	if text = strings.TrimSpace(text); text != "" {
		r.progress(text)
	}
}

func (relay) Status(string) {}

func (relay) Live() bool { return false }

// Run runs the /chatapps verb that acts on one chat app: on, off, reconnect or fix, with the words after it. Turning an app on or off and
// fixing it run only for a person at an icebath client who may lower a protection, as Turn and Fix do: an app turned on lets people
// in that chat app message the agent, and a fix writes a setting or installs a program. A reconnect runs for that person and for a chat
// sender whose chat app lets them run every command. Off and fix act once the words end with confirm, and otherwise say what they would
// do. It returns the answer and, when turning an app on is refused for missing settings, the settings section to open.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, from From, verb string, words []string) (said, section string, err error) {
	verb = strings.ToLower(verb)
	confirmed := len(words) > 1 && strings.EqualFold(words[len(words)-1], "confirm")
	if confirmed {
		words = words[:len(words)-1]
	}
	switch verb {
	case "on", "off", "fix":
		if err := held(from, verb); err != nil {
			return "", "", err
		}
	case "reconnect":
		if from.Restricted {
			return "", "", errors.New("Only command admins can run /chatapps reconnect here.")
		}
	default:
		return "", "", fmt.Errorf("/chatapps has no verb %s that acts on a chat app.", strs.Typed(verb))
	}
	if len(words) != 1 {
		return "", "", fmt.Errorf("Name one chat app after /chatapps %s, such as /chatapps %s telegram. /chatapps lists them.", verb, verb)
	}
	name := words[0]
	switch verb {
	case "on":
		platform, app, _, err := v.find(cfg, name)
		if err != nil {
			return "", "", err
		}
		if state := app.GetState(); state != gatewayv1.State_STATE_OFF && state != gatewayv1.State_STATE_INCOMPLETE {
			return platform.Title + " is already on. /chatapps shows how it is doing.", "", nil
		}
		_, err = v.Turn(cfg, platform.Name, true)
		if r, ok := errors.AsType[*refused](err); ok && r.code == connect.CodeFailedPrecondition {
			return r.said, gatewayconfig.Platform(platform.Name), nil
		}
		if err != nil {
			return "", "", err
		}
		return platform.Title + " is turned on and connects in a moment. /chatapps shows how it is doing.", "", nil
	case "off":
		platform, app, _, err := v.find(cfg, name)
		if err != nil {
			return "", "", err
		}
		if app.GetState() == gatewayv1.State_STATE_OFF {
			return platform.Title + " is already off.", "", nil
		}
		if !confirmed {
			return "Turning " + platform.Title + " off stops the agent replying there, and its settings are kept. Send /chatapps off " +
				platform.Name + " confirm to turn it off.", "", nil
		}
		if _, err := v.Turn(cfg, platform.Name, false); err != nil {
			return "", "", err
		}
		return platform.Title + " is turned off, and its settings are kept. /chatapps on " + platform.Name + " turns it on again.", "", nil
	case "reconnect":
		platform, err := v.Reconnect(cfg, name)
		if err != nil {
			return "", "", err
		}
		return platform.Title + " is reconnecting. /chatapps shows how it is doing.", "", nil
	}
	platform, app, _, err := v.find(cfg, name)
	if err != nil {
		return "", "", err
	}
	if !confirmed {
		if why := gateway.Unready(cfg, platform); why != "" {
			return "", "", errors.New(why)
		}
		if !fixable(app) {
			return "", "", fmt.Errorf("%s has nothing to fix.", platform.Title)
		}
		return app.GetFixAsk() + " Send /chatapps fix " + platform.Name + " confirm to go ahead.", "", nil
	}
	var progress []string
	fixed, err := v.Fix(ctx, cfg, platform.Name, true, func(line string) { progress = append(progress, line) })
	if err != nil {
		return "", "", errors.New(strings.Join(append(progress, err.Error()), "\n"))
	}
	return strings.Join(append(progress, fixed), "\n"), "", nil
}

// held refuses verb to a sender who is not a person at an icebath client, or who may not lower a protection.
func held(from From, verb string) error {
	what := map[string]string{
		"on":  "turns on a chat app, which lets people in that app message the agent",
		"off": "turns off a chat app, which stops the agent replying there",
		"fix": "writes a setting or installs a program for a chat app",
	}[verb]
	switch {
	case !from.Own:
		return fmt.Errorf("/chatapps %s %s, so it runs only in an icebath client, not from a chat app.", verb, what)
	case from.Guard != "":
		return fmt.Errorf("/chatapps %s %s, so it was not run. %s", verb, what, strs.Full(from.Guard))
	}
	return nil
}

// Said describes the chat apps of cfg's profile for /chatapps, in the order a person reads them: each app's short status with what
// its state says, and for a person at an icebath client the notes an app asks the person to act on and the verb that does the next
// step. A chat sender is never shown a note, which may hold a code that links an account, or a webhook address.
func (v *Verbs) Said(cfg *config.Config, from From) string {
	listed := v.Apps(cfg)
	if len(listed.GetApps()) == 0 {
		return "No chat apps are available. /chatapps catalog lists the ones you can add."
	}
	lines := []string{fmt.Sprintf("**Chat apps**: %d connected, %d turned on.", listed.GetConnected(), listed.GetEnabled())}
	for _, app := range listed.GetApps() {
		lines = append(lines, "- "+app.GetTitle()+" (`"+app.GetName()+"`): "+strings.Join(told(app, from.Own), " "))
	}
	return strings.Join(lines, "\n")
}

// told returns the sentences of app's line in /chatapps: its short status, what its state says, and, for a person at an icebath client
// (own), the note it asks the person to act on and the verb that does the next step.
func told(app *gatewayv1.App, own bool) []string {
	out := []string{strs.Sentence(app.GetStanding())}
	switch app.GetState() {
	case gatewayv1.State_STATE_CONNECTED:
		if account := app.GetAccount(); account != "" {
			out = append(out, "Account "+account+".")
		}
	case gatewayv1.State_STATE_FAILED:
		out = append(out, strs.Full(strs.Filled(app.GetProblem(), "The last connection attempt failed")))
		if next := app.GetNext(); next != nil && !app.GetPaused() {
			if until := time.Until(next.AsTime()); until > 0 {
				out = append(out, "Next try in "+strs.About(until)+".")
			}
		}
	case gatewayv1.State_STATE_INCOMPLETE:
		out = append(out, app.GetTitle()+" needs more settings to connect.")
	case gatewayv1.State_STATE_ELSEWHERE:
		out = append(out, app.GetTitle()+" is connected in another icebath process.")
	}
	if !own {
		return out
	}
	if note := app.GetNote(); note != "" && app.GetState() != gatewayv1.State_STATE_OFF {
		out = append(out, strs.Full(note))
	}
	switch {
	case app.GetState() == gatewayv1.State_STATE_INCOMPLETE:
		out = append(out, "Fill them in with /settings "+app.GetSection()+".")
	case slices.Contains(app.GetActions(), gatewayv1.AppAction_APP_ACTION_FIX):
		out = append(out, "/chatapps fix "+app.GetName()+" fixes it.")
	case slices.Contains(app.GetActions(), gatewayv1.AppAction_APP_ACTION_TURN_ON):
		out = append(out, "/chatapps on "+app.GetName()+" turns it on.")
	case app.GetState() == gatewayv1.State_STATE_FAILED:
		out = append(out, "/chatapps reconnect "+app.GetName()+" tries again now.")
	}
	return out
}
