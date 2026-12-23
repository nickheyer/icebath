package server

import (
	"cmp"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// state maps a gateway status to its protobuf State. Default-enabled apps without credentials appear as OFF, and user-enabled apps
// missing settings appear as INCOMPLETE.
func state(cfg *config.Config, status gateway.Status) gatewayv1.State {
	switch {
	case !status.Wanted && !gateway.Chosen(cfg, status.Platform):
		return gatewayv1.State_STATE_OFF
	case !status.Wanted:
		return gatewayv1.State_STATE_INCOMPLETE
	}
	switch status.State {
	case gateway.Connecting:
		return gatewayv1.State_STATE_CONNECTING
	case gateway.Connected:
		return gatewayv1.State_STATE_CONNECTED
	case gateway.Failed:
		return gatewayv1.State_STATE_FAILED
	}
	// Apps without a local connection are either starting locally or connected in another process.
	if status.Here {
		return gatewayv1.State_STATE_CONNECTING
	}
	return gatewayv1.State_STATE_ELSEWHERE
}

// waits reports whether app needs the person: its last connection attempt failed, it is turned on but misses required settings, or a
// note asks the person to act. An app turned off never does.
func waits(app *gatewayv1.App) bool {
	switch app.GetState() {
	case gatewayv1.State_STATE_OFF:
		return false
	case gatewayv1.State_STATE_FAILED, gatewayv1.State_STATE_INCOMPLETE:
		return true
	}
	return app.GetNote() != ""
}

// rank places app in the order a person reads the list: the apps that need the person, then the apps turned on, then the apps off.
func rank(app *gatewayv1.App) int {
	switch {
	case app.GetWaits():
		return 0
	case app.GetState() == gatewayv1.State_STATE_OFF:
		return 2
	}
	return 1
}

// standing returns the short status of app: the program it needs or the state of its remedy first, then what its connection does.
func standing(app *gatewayv1.App) string {
	on := app.GetState() != gatewayv1.State_STATE_OFF
	if program := app.GetNeeds(); program != "" && on {
		return "Needs " + program
	}
	if remedy := app.GetRemedy(); remedy != nil && on {
		return cmp.Or(remedy.GetState(), "Action needed")
	}
	switch app.GetState() {
	case gatewayv1.State_STATE_CONNECTED:
		if app.GetNote() != "" {
			return "Action needed"
		}
		return "Connected"
	case gatewayv1.State_STATE_CONNECTING:
		if app.GetNote() != "" {
			return "Action needed"
		}
		return "Connecting"
	case gatewayv1.State_STATE_FAILED:
		if app.GetPaused() {
			return "Reconnecting paused"
		}
		return "Not connected"
	case gatewayv1.State_STATE_INCOMPLETE:
		return "Not set up"
	case gatewayv1.State_STATE_ELSEWHERE:
		return "Running elsewhere"
	}
	return "Off"
}

// actions returns what a person can do with app in its state: turn on an app that is off, and otherwise fix one that needs a program
// or offers a remedy, or reconnect one this process runs, and turn it off.
func actions(app *gatewayv1.App) []gatewayv1.AppAction {
	switch app.GetState() {
	case gatewayv1.State_STATE_OFF:
		return []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_TURN_ON}
	case gatewayv1.State_STATE_INCOMPLETE, gatewayv1.State_STATE_ELSEWHERE:
		return []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_TURN_OFF}
	}
	if fixable(app) {
		return []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_FIX, gatewayv1.AppAction_APP_ACTION_TURN_OFF}
	}
	return []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_RECONNECT, gatewayv1.AppAction_APP_ACTION_TURN_OFF}
}

// fixable reports whether app is on and needs a program or offers a remedy, which Fix applies.
func fixable(app *gatewayv1.App) bool {
	return app.GetState() != gatewayv1.State_STATE_OFF && (app.GetNeeds() != "" || app.GetRemedy() != nil)
}

// fixAsk returns the question to ask the person before fixing app: the program it installs, or the remedy's own question with the
// consent text of the remedy's setting when it has one. It is empty when app has nothing to fix.
func fixAsk(cfg *config.Config, app *gatewayv1.App) string {
	if !fixable(app) {
		return ""
	}
	if program := app.GetNeeds(); program != "" {
		return "Install " + program + "? " + app.GetTitle() + " connects once it is installed."
	}
	ask := strs.Full(cmp.Or(app.GetRemedy().GetAsk(), "Turn on "+app.GetRemedy().GetKey()+" and connect "+app.GetTitle()+" again?"))
	if _, setting, ok := cfg.Setting(app.GetRemedy().GetKey()); ok && setting.Consent != "" {
		ask += " " + strs.Full(setting.Consent)
	}
	return ask
}

// appOf describes the chat app of status in cfg's profile, without its pause fields.
func appOf(cfg *config.Config, status gateway.Status) *gatewayv1.App {
	app := &gatewayv1.App{Name: status.Platform.Name, Title: status.Platform.Title, About: status.Platform.About, State: state(cfg, status),
		Section: gatewayconfig.Platform(status.Platform.Name), Attempts: int32(status.Tries), Attention: status.Attention}
	// Ignore stale connection diagnostics for disabled or unconfigured apps.
	if status.Wanted {
		app.Problem, app.Note, app.Needs = status.Problem, status.Note, status.Needs
		if remedy := status.Remedy; remedy != nil {
			app.Remedy = &gatewayv1.Remedy{Key: remedy.Key, State: remedy.State, Ask: remedy.Ask}
		}
		app.Account, app.Webhook = strs.Filled(status.Identity.Name, status.Identity.ID), status.Webhook
		if !status.Since.IsZero() {
			app.Since = timestamppb.New(status.Since)
		}
		if !status.Next.IsZero() {
			app.Next = timestamppb.New(status.Next)
		}
	}
	if !status.Failing.IsZero() {
		app.Failing = timestamppb.New(status.Failing)
	}
	return app
}

// judged fills what the server derives from the rest of app: whether it needs the person, its short status, what can be done with it,
// and the question to ask before fixing it.
func judged(cfg *config.Config, app *gatewayv1.App) {
	app.Waits = waits(app)
	app.Standing = standing(app)
	app.Actions = actions(app)
	app.FixAsk = fixAsk(cfg, app)
}

// ordered sorts apps in the order a person reads them, keeping the server's order inside each group, and counts the apps connected and
// the apps turned on.
func ordered(apps []*gatewayv1.App) *gatewayv1.ListResponse {
	slices.SortStableFunc(apps, func(a, b *gatewayv1.App) int { return cmp.Compare(rank(a), rank(b)) })
	listed := &gatewayv1.ListResponse{Apps: apps}
	for _, app := range apps {
		if app.GetState() == gatewayv1.State_STATE_CONNECTED {
			listed.Connected++
		}
		if app.GetState() != gatewayv1.State_STATE_OFF {
			listed.Enabled++
		}
	}
	return listed
}

// due returns when the earliest failing app of statuses passes the reconnect alert time of cfg and needs attention, or the zero time
// when none will.
func due(cfg *config.Config, statuses []gateway.Status) time.Time {
	after := cfg.GetDuration(gatewayconfig.ReconnectAttention)
	if after <= 0 {
		return time.Time{}
	}
	var at time.Time
	for _, status := range statuses {
		if status.State != gateway.Failed || status.Attention || status.Failing.IsZero() {
			continue
		}
		if when := status.Failing.Add(after); at.IsZero() || when.Before(at) {
			at = when
		}
	}
	return at
}
