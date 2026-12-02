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

// Label every sandbox icebath makes on Daytona carries, naming the task it serves
const taskLabel = "icebath_task_id"

// A sandbox icebath made on a Daytona account
type Sandbox struct {
	ID, Name string
	// It is started, and so costs while it runs
	Started bool
}

// The sandboxes icebath made on the Daytona account of the profile, and a key that tells that account from another without naming its
// credentials; nothing for a profile with no account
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

// Stops the sandbox of the profile's account, keeping its files
func StopSandbox(ctx context.Context, cfg *config.Config, id string) error {
	return onSandbox(ctx, cfg, id, func(sandbox *daytona.Sandbox) error { return sandbox.Stop(ctx) })
}

// Deletes the sandbox of the profile's account with its files, one Daytona no longer has being no failure
func DeleteSandbox(ctx context.Context, cfg *config.Config, id string) error {
	return onSandbox(ctx, cfg, id, func(sandbox *daytona.Sandbox) error { return sandbox.Delete(ctx) })
}

// Runs the step on the sandbox of the id, a sandbox that is gone being no failure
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
