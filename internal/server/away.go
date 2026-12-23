package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// ProfileHere resolves the request's profile like Profile and refuses one a plugin runs elsewhere. Procedures that start programs, reach
// stores or read keys the profile's own files name resolve their profile through it: that backend writes those files, so this host
// acts on none of them.
func ProfileHere(ctx context.Context, cfg *config.Config, name string) (*config.Config, error) {
	found, err := Profile(ctx, cfg, name)
	if err != nil {
		return nil, err
	}
	if away := found.Away(); away != nil {
		return nil, Refuse(connect.CodeFailedPrecondition, errors.New(away.Error()))
	}
	return found, nil
}
