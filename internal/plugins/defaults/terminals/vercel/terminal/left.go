package terminal

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Filename storing sandbox snapshot IDs per task inside the profile directory.
const snapshotsFile = "vercel_sandbox_snapshots.json"

// Snapshots returns saved Vercel sandbox snapshot IDs keyed by task name.
func Snapshots(cfg *config.Config) map[string]string {
	return terminal.NewSnapshots(cfg, snapshotsFile).All()
}

// DeleteSnapshot deletes a Vercel sandbox snapshot, ignoring HTTP 404 responses.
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
