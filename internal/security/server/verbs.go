package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Lowers holds what, which does what changes says, to the user of an icebath client. A repair changes a setting or a file and a
// dismissal changes which findings count, so neither is a chat sender's (tools.AuthorOf) or a sender's who may not lower a protection
// (tools.GuardOf), and a connection is held to CanLower as SecurityService.Repair and Dismiss are (server.Demand), which refuses an
// agent's own ticket and a ticket without the capability. Password and in-process callers pass.
func Lowers(ctx context.Context, what, changes string) error {
	switch {
	case tools.AuthorOf(ctx) != (tools.Author{}):
		return connect.NewError(connect.CodePermissionDenied, what+" "+changes+", so it runs only from an icebath client, not from a chat app.")
	case tools.GuardOf(ctx) != "":
		return connect.NewError(connect.CodePermissionDenied, what+" "+changes+", so it was not run. "+tools.GuardOf(ctx))
	}
	return server.Demand(ctx, server.CanLower, what)
}

// Repair runs the automatic repairs of ids, or of every open finding that has one, for the caller in ctx, held as Lowers holds it.
// /security, the HTTP API and the doctor's repairs run repairs through it, and SecurityService through its guard.
func Repair(ctx context.Context, audit *security.Security, cfg *config.Config, ids []string, what string) ([]security.Repaired,
	security.Report, error) {
	if err := Lowers(ctx, what, "changes this profile's settings or files on the server's computer"); err != nil {
		return nil, security.Report{}, err
	}
	return audit.Repair(ctx, cfg, ids)
}

// Dismiss dismisses ids, or restores them, for the caller in ctx, held as Lowers holds it. /security and the HTTP API dismiss through
// it, and SecurityService through its guard.
func Dismiss(ctx context.Context, audit *security.Security, cfg *config.Config, ids []string, restore bool, what string) (security.Report,
	error) {
	if err := Lowers(ctx, what, "changes which security findings count"); err != nil {
		return security.Report{}, err
	}
	return audit.Dismiss(cfg, ids, restore)
}

// Guarded wraps a finding's repair for a caller that reaches it without SecurityService, such as /doctor fix, so it is held as Lowers
// holds it. A nil repair stays nil.
func Guarded(finding security.Finding) func(ctx context.Context) (string, error) {
	if finding.Repair == nil {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		err := Lowers(ctx, "Repairing "+finding.Title, "changes this profile's settings or files on the server's computer")
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			// The doctor says the refusal as a sentence of its own, without the code a client reads.
			return "", errors.New(refused.Message())
		}
		if err != nil {
			return "", err
		}
		return finding.Repair(ctx)
	}
}
