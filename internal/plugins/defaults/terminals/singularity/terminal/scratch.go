package terminal

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	singularityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How long a verdict on the scratch folder's size holds
const usageTTL = 5 * time.Minute

// Folder of overlays and the image cache: the setting's, else a writable /scratch of the user the profile's USER names, else the sandboxes
// folder's singularity
func scratchDir(cfg *config.Config) (string, error) {
	scratch := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(singularityconfig.ScratchDir)))
	if scratch == "" {
		sandboxes, err := terminal.SandboxDir(cfg)
		if err != nil {
			return "", err
		}
		scratch = filepath.Join(sandboxes, "singularity")
		if fsx.IsDir("/scratch") && terminal.Writable("/scratch") {
			user, ok := cfg.LookupEnv("USER")
			if !ok {
				user = "icebath"
			}
			scratch = filepath.Join("/scratch", user, "icebath-agent")
			if err := os.MkdirAll(scratch, 0o755); err != nil {
				return "", err
			}
			log.Info().Msgf("Using /scratch for sandboxes: %s", scratch)
		}
	}
	return scratch, os.MkdirAll(scratch, 0o755)
}

// Folder the .sif images are kept in: the setting's, else .apptainer in the scratch folder
func cacheDir(cfg *config.Config) (string, error) {
	cache := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(singularityconfig.CacheDir)))
	if cache == "" {
		scratch, err := scratchDir(cfg)
		if err != nil {
			return "", err
		}
		cache = filepath.Join(scratch, ".apptainer")
	}
	return cache, os.MkdirAll(cache, 0o755)
}

// What the sandboxes of the profile keep on this computer, read without making anything, those that are there: the overlays and other
// icebath entries of its scratch folders, and what icebath built for them. The cache of a scratch folder of icebath's is icebath's whole,
// the images built from every source and what Apptainer downloaded for them; of a cache the settings name, only the images icebath built
func Made(cfg *config.Config) (overlays, images []string) {
	scratches := []string{fsx.ExpandHome(strings.TrimSpace(cfg.GetString(singularityconfig.ScratchDir)))}
	if scratches[0] == "" {
		scratch := filepath.Join(cfg.ProfileDir(cfg.Profile()), "sandboxes", "singularity")
		if custom := strings.TrimSpace(cfg.GetString(terminalconfig.SandboxDir)); custom != "" {
			scratch = filepath.Join(fsx.ExpandHome(custom), "singularity")
		}
		scratches = []string{scratch}
		user, ok := cfg.LookupEnv("USER")
		if !ok {
			user = "icebath"
		}
		if shared := filepath.Join("/scratch", user, "icebath-agent"); fsx.IsDir(shared) {
			scratches = append([]string{shared}, scratches...)
		}
	}
	cache := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(singularityconfig.CacheDir)))
	for _, scratch := range scratches {
		overlays = append(overlays, entries(scratch)...)
		if own := filepath.Join(scratch, ".apptainer"); cache == "" && fsx.IsDir(own) {
			images = append(images, own)
		}
	}
	if cache != "" {
		images = builtIn(cfg, cache)
	}
	return overlays, images
}

// Every icebath entry of a scratch folder, the overlays included
func entries(scratch string) []string {
	found, _ := filepath.Glob(filepath.Join(scratch, "icebath-*"))
	return found
}

// Notes a scratch folder an instance used, swept as icebath stops
func (r *registrant) remember(scratch string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.scratches, scratch) {
		r.scratches = append(r.scratches, scratch)
	}
}

// Bytes of every regular file under root, links to files followed
func treeBytes(root string) int64 {
	var total int64
	if !fsx.IsDir(root) {
		return 0
	}
	filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || p == root {
			return nil
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			total += st.Size()
		}
		return nil
	})
	return total
}

// Warns when the scratch folder's sandboxes take more than the disk warning, the verdict held five minutes, never after a failed scan
func (r *registrant) checkUsage(cfg *config.Config) bool {
	r.mu.Lock()
	if r.usage.set && time.Since(r.usage.stamp) < usageTTL {
		over := r.usage.over
		r.mu.Unlock()
		return over
	}
	r.mu.Unlock()
	scratch, err := scratchDir(cfg)
	if err != nil {
		log.Debug().Err(err).Msg("Disk usage warning check failed")
		return false
	}
	var total int64
	for _, p := range entries(scratch) {
		total += treeBytes(p)
	}
	gigabytes := float64(total) / math.Pow(1024, 3)
	threshold := cast.ToFloat64(cfg.Get(singularityconfig.DiskWarning))
	over := gigabytes > threshold
	if over {
		// The threshold is said as the settings write it
		log.Warn().
			Msgf("Singularity scratch disk usage (%.1fGB) exceeds threshold (%vGB).", gigabytes, cfg.Written(singularityconfig.DiskWarning))
	}
	r.mu.Lock()
	r.usage.stamp, r.usage.set, r.usage.over = time.Now(), true, over
	r.mu.Unlock()
	return over
}
