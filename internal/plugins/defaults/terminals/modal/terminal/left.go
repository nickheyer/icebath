package terminal

import (
	"context"
	"errors"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Filename storing persisted Modal sandbox snapshot IDs.
const snapshotsFile = "modal_snapshots.json"

// Snapshots returns persisted Modal snapshot IDs keyed by task for the profile.
func Snapshots(cfg *config.Config) map[string]string {
	return terminal.NewSnapshots(cfg, snapshotsFile).All()
}

// DeleteSnapshot deletes a Modal image snapshot, ignoring missing snapshots.
func DeleteSnapshot(ctx context.Context, cfg *config.Config, id string) error {
	client, err := newClient(cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	err = client.Images.Delete(ctx, id, nil)
	if _, ok := errors.AsType[modal.NotFoundError](err); ok {
		return nil
	}
	return err
}
