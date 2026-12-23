package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"

	apiclient "github.com/daytona/clients/api-client-go"
	"github.com/daytona/clients/sdk-go/pkg/daytona"
	sdkerrors "github.com/daytona/clients/sdk-go/pkg/errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Labels applied to icebath-managed Daytona sandboxes: the task, the profile on this computer that made the sandbox (terminal.ProfileTag)
// and this computer's icebath, so an account several profiles and computers share keeps each one's sandboxes apart.
const (
	taskLabel     = "icebath_task_id"
	profileLabel  = "icebath_profile"
	computerLabel = "icebath_computer"
)

// sandboxName builds a unique Daytona sandbox name for cfg's profile and task so profiles and hosts sharing an account do not collide.
func sandboxName(cfg *config.Config, task string) string {
	return "icebath-" + terminal.SafeName(terminal.ProfileTag(cfg)+"-"+task)
}

// labels returns the Daytona sandbox labels identifying cfg's profile, host, and task.
func labels(cfg *config.Config, task string) map[string]string {
	return map[string]string{taskLabel: task, profileLabel: terminal.ProfileTag(cfg), computerLabel: computer(cfg)}
}

// computer computes a 16-hex-digit host identifier from the hostname and resolved icebath config directory.
func computer(cfg *config.Config) string {
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(host + "\x00" + fsx.Resolved(cfg.Dir())))
	return hex.EncodeToString(sum[:8])
}

// Sandbox represents an icebath-managed Daytona sandbox.
type Sandbox struct {
	ID, Name string
	// Profile on this computer that made the sandbox (terminal.ProfileTag).
	Profile string
	// True while the sandbox is running.
	Started bool
}

// SandboxesOf lists the icebath sandboxes this computer made on the profile's Daytona account, for any of its profiles, and returns an
// opaque account hash. Sandboxes another computer made on the account are never listed. Returns hasAccount=false if the profile has no
// Daytona credentials.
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
	prefix, here := "icebath-", computer(cfg)
	var out []Sandbox
	for sandbox, err := range client.ListSeq(ctx, &daytona.ListSandboxesQuery{Name: &prefix}) {
		if err != nil {
			return out, account, true, err
		}
		if _, ours := sandbox.Labels[taskLabel]; !ours || sandbox.Labels[computerLabel] != here {
			continue
		}
		out = append(out, Sandbox{ID: sandbox.ID, Name: sandbox.Name, Profile: sandbox.Labels[profileLabel],
			Started: sandbox.State == apiclient.SANDBOXSTATE_STARTED})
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
