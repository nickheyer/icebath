package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	apiclient "github.com/daytona/clients/api-client-go"
	"github.com/daytona/clients/sdk-go/pkg/daytona"
	sdkerrors "github.com/daytona/clients/sdk-go/pkg/errors"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Label applied to icebath-managed Daytona sandboxes with their task ID.
const taskLabel = "icebath_task_id"

// Sandbox represents an icebath-managed Daytona sandbox.
type Sandbox struct {
	ID, Name string
	// True while the sandbox is running.
	Started bool
}

// SandboxesOf lists icebath sandboxes for the profile's Daytona account and returns an opaque account hash.
// Returns hasAccount=false if the profile has no Daytona credentials.
func SandboxesOf(ctx context.Context, cfg *config.Config) ([]Sandbox, string, bool, error) {
	a := accountOf(cfg)
	if !a.signed() {
		return nil, "", false, nil
	}
	sum := sha256.Sum256([]byte(a.key + "\x00" + a.jwt + "\x00" + a.organization))
	account := hex.EncodeToString(sum[:8])
	client, err := newClient(cfg)
	if err != nil {
		return nil, account, true, err
	}
	defer client.Close(context.WithoutCancel(ctx))
	prefix := "icebath-"
	var out []Sandbox
	for sandbox, err := range client.ListSeq(ctx, &daytona.ListSandboxesQuery{Name: &prefix}) {
		if err != nil {
			return out, account, true, err
		}
		if _, ours := sandbox.Labels[taskLabel]; !ours {
			continue
		}
		out = append(out, Sandbox{ID: sandbox.ID, Name: sandbox.Name, Started: sandbox.State == apiclient.SANDBOXSTATE_STARTED})
	}
	return out, account, true, nil
}

// StopSandbox stops a Daytona sandbox while preserving its filesystem.
func StopSandbox(ctx context.Context, cfg *config.Config, id string) error {
	return onSandbox(ctx, cfg, id, func(sandbox *daytona.Sandbox) error { return sandbox.Stop(ctx) })
}

// DeleteSandbox deletes a Daytona sandbox and its filesystem, ignoring missing sandboxes.
func DeleteSandbox(ctx context.Context, cfg *config.Config, id string) error {
	return onSandbox(ctx, cfg, id, func(sandbox *daytona.Sandbox) error { return sandbox.Delete(ctx) })
}

// onSandbox runs step on the sandbox with the given ID, ignoring not-found errors.
func onSandbox(ctx context.Context, cfg *config.Config, id string, step func(sandbox *daytona.Sandbox) error) error {
	client, err := newClient(cfg)
	if err != nil {
		return err
	}
	defer client.Close(context.WithoutCancel(ctx))
	sandbox, err := client.Get(ctx, id)
	if errors.Is(err, sdkerrors.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return step(sandbox)
}
