package slash

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ChatVerbose answers /verbose in a chat app, where it steps the tool progress of that chat app to its next mode.
type ChatVerbose interface {
	Verbose(ctx context.Context, cfg *config.Config, session string) (string, error)
}

// statusCommands are /battery, which reports the battery of the computer the server runs on, and /verbose, which steps the tool
// progress of the chat app it is sent from. How an icebath client draws a session (its timestamps, spacing, detail level, status line
// and tool calls) is the client's own, so no command here changes it.
type statusCommands struct {
	agent Agent
	chat  ChatVerbose
}

func (c statusCommands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "battery",
			Usage:       "[status]",
			Help:        "Show the battery charge of the computer the server runs on",
			Run:         c.battery,
			LocalOnly:   true,
			Sessionless: true,
			ReadOnly:    true,
		},
		{
			Name:        "verbose",
			Help:        "Step which tool calls this chat app shows during a reply",
			Run:         c.verbose,
			ChatGate:    gatewayconfig.ProgressCommand,
			Off:         surface.Direct(),
			Sessionless: true,
			// An icebath client chooses itself which tool calls it shows, so the command is a chat app's alone.
			Who: []slash.Who{{Callers: slash.Chats, Because: "sets the tool progress of a chat app",
				Instead: "Your icebath client chooses itself which tool calls it shows."}},
		},
	}
}

func (c statusCommands) battery(_ context.Context, call *slash.Call) (string, error) {
	if arg := strings.TrimSpace(call.Argument); arg != "" && !strings.EqualFold(arg, "status") && !strings.EqualFold(arg, "show") {
		return "", errors.New("Usage: /battery [status].")
	}
	return formatBatteryProto(c.agent.Battery()), nil
}

func formatBatteryProto(b *agentv1.BatteryResponse) string {
	if b == nil || !b.GetAvailable() {
		return "No readable battery detected."
	}
	draining := !b.GetPlugged() && !b.GetCharging()
	return formatBattery(int(b.GetPercent()), b.GetPlugged(), b.GetCharging(), draining, b.GetSaver(),
		time.Duration(b.GetSecondsLeft())*time.Second)
}

func formatBattery(percent int, plugged, charging, draining, saver bool, left time.Duration) string {
	charge := ""
	if percent >= 0 {
		charge = " at " + strconv.Itoa(percent) + "%"
	}
	var said string
	switch {
	case draining && left > 0:
		said = "On battery" + charge + ", " + strs.Rounded(left) + " remaining."
	case draining:
		said = "On battery" + charge + "."
	case charging:
		said = "Plugged in and charging" + charge + "."
	case plugged:
		said = "Plugged in" + charge + "."
	case charge != "":
		said = "Battery" + charge + "."
	default:
		said = "Battery charge unknown."
	}
	if saver {
		said += " Power saver mode active."
	}
	return said
}

// verbose hands /verbose over to the gateway, which owns the tool progress of each chat app.
func (c statusCommands) verbose(ctx context.Context, call *slash.Call) (string, error) {
	if c.chat == nil {
		return "", gateway.ErrNoChat
	}
	return c.chat.Verbose(ctx, call.Config, call.SessionID)
}
