package terminal

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// File of the profile's folder the snapshots of its sandboxes are recorded in
const snapshotsFile = "vercel_sandbox_snapshots.json"

// Snapshots of the sandboxes of the profile kept on Vercel, by the task each one restores, as the profile's folder records them
func Snapshots(cfg *config.Config) map[string]string {
	return terminal.NewSnapshots(cfg, snapshotsFile).All()
}

// Deletes a snapshot kept on Vercel with the credentials of the profile, one Vercel no longer has being no failure
func DeleteSnapshot(ctx context.Context, cfg *config.Config, id string) error {
	creds, err := credentialsOf(cfg)
	if err != nil {
		return err
	}
	c := &client{credentials: creds, http: newHTTP(cfg)}
	err = c.json(ctx, "DELETE", "/v1/sandboxes/snapshots/"+id, nil, nil, 60*time.Second)
	if failure, ok := errors.AsType[*apiError](err); ok && failure.Status == http.StatusNotFound {
		return nil
	}
	return err
}
