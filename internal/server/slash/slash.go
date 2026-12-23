// Package slash implements /confirm and /refuse for interactive approval of pending server requests.
package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

type commands struct {
	server *server.Server
}

func Register(host *slash.Slash, srv *server.Server) {
	host.Register(commands{server: srv})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "confirm", Usage: "[code]",
			Help: "Approve a pending request that requires interactive confirmation", Run: c.confirm},
		{Name: "refuse", Usage: "<code>", Help: "Deny a pending confirmation request", Run: c.refuse},
	}
}

func (c commands) confirm(ctx context.Context, call *slash.Call) (string, error) {
	return c.answer(ctx, call, "confirm", true)
}

func (c commands) refuse(ctx context.Context, call *slash.Call) (string, error) {
	return c.answer(ctx, call, "refuse", false)
}

// answer resolves a pending confirmation request by code, or lists waiting requests when no code
// is provided. Only direct interactive input from a local icebath window is accepted. Chat
// senders, scheduled runs, and unverified clients are rejected.
func (c commands) answer(ctx context.Context, call *slash.Call, name string, allow bool) (string, error) {
	if tools.AuthorOf(ctx) != (tools.Author{}) || !access.Local(strings.ToLower(strings.TrimSpace(call.Platform))) {
		return "", errors.New("/" + name + " requires interactive approval in a local icebath window.")
	}
	if why := tools.GuardOf(ctx); why != "" {
		return "", errors.New("/" + name + " was not run. " + why)
	}
	profile := call.Config.Profile()
	code := strings.TrimSpace(call.Argument)
	if code == "" || slash.Helping(code) {
		waiting := c.server.Confirming(profile)
		if len(waiting) == 0 {
			return "No requests are waiting for confirmation.", nil
		}
		return "Pending confirmation requests:\n" + strings.Join(waiting, "\n") + "\nRun /confirm <code> to allow a request, or /refuse <code> to deny it.", nil
	}
	asked, found := c.server.Confirm(profile, code, allow)
	switch {
	case !found:
		return "", errors.New("No pending request found for code " + strings.ToUpper(code) + ". It may have expired. Run /confirm to list " +
			"pending requests.")
	case allow:
		return "Allowed once: " + asked + ".", nil
	}
	return "Refused: " + asked + ".", nil
}
