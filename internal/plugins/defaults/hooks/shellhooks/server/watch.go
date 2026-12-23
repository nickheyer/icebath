package server

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	shellhooks "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
)

// watchLook is how often a watch reads the listing again while the file system cannot tell it of every change to the files it covers.
const watchLook = 2 * time.Second

// Watch sends the listing of cfg's profile with send at once and again each time it differs from the last one sent, until ctx ends or
// send fails. It wakes on the registrant's own changes, on setting changes, and on changes to the allowlist, the runs file, the hook
// folder roots, every HOOK.yaml and the files it names, and the scripts of configured hooks.
func (v *Verbs) Watch(ctx context.Context, cfg *config.Config, send func(*hooksv1.ListResponse) error) error {
	changes := make(chan struct{}, 1)
	poke := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	profile := cfg.Profile()
	stopShell := v.shell.Listen(func(name string) {
		if name == profile {
			poke()
		}
	})
	defer stopShell()
	stopFresh := cfg.Fresh(func(name string) {
		if name == "" || name == profile {
			poke()
		}
	})
	defer stopFresh()
	watch := fsx.NewWatch(v.watched(cfg)...)
	defer watch.Close()
	var last *hooksv1.ListResponse
	for {
		listing, err := v.List(cfg)
		if err != nil {
			return err
		}
		if last == nil || !proto.Equal(last, listing) {
			if err := send(listing); err != nil {
				return err
			}
			last = listing
		}
		watch.Set(v.watched(cfg)...)
		var look <-chan time.Time
		if !watch.Works() {
			look = time.After(watchLook)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
		case <-watch.Changed():
			v.shell.Rescan(cfg)
		case <-look:
			v.shell.Rescan(cfg)
		}
	}
}

// watched lists the files whose change can change the listing of cfg's profile: the allowlist, the runs file, the hook folder roots,
// every HOOK.yaml in them and the files a readable one names, and the scripts of configured hooks.
func (v *Verbs) watched(cfg *config.Config) []string {
	paths := []string{shellhooks.Allowlist(cfg), filepath.Join(cfg.ProfileDir(cfg.Profile()), shellhooks.RunsFile)}
	for _, root := range shellhooks.Roots(cfg) {
		paths = append(paths, root)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				paths = append(paths, filepath.Join(root, entry.Name(), folders.Manifest))
			}
		}
	}
	for _, f := range v.shell.Folders(cfg) {
		paths = append(paths, f.Folder.Files...)
	}
	for _, spec := range v.shell.Configured(cfg) {
		if script := shellhooks.Script(spec.Command); script != "" {
			paths = append(paths, script)
		}
	}
	return paths
}
