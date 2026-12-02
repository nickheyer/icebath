package terminal

import (
	"context"
	"errors"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// File of the profile's folder the snapshots of its sandboxes are recorded in
const snapshotsFile = "modal_snapshots.json"

// Snapshots of the sandboxes of the profile kept on Modal, by the task each one restores, as the profile's folder records them
func Snapshots(cfg *config.Config) map[string]string {
	return terminal.NewSnapshots(cfg, snapshotsFile).All()
}

// Deletes a snapshot kept on Modal with the account of the profile, one Modal no longer has being no failure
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
