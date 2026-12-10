package terminal

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	singularityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// usageTTL is how long a cached scratch disk usage check remains valid.
const usageTTL = 5 * time.Minute

// scratchDir returns the directory for overlays and image caches from settings, a writable /scratch/$USER/icebath-agent path, or the singularity sandbox directory.
func scratchDir(cfg *config.Config) (string, error) {
	scratch := cfg.GetPath(singularityconfig.ScratchDir)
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

// cacheDir returns the .sif image cache directory from settings, or .apptainer inside the scratch directory.
func cacheDir(cfg *config.Config) (string, error) {
	cache := cfg.GetPath(singularityconfig.CacheDir)
	if cache == "" {
		scratch, err := scratchDir(cfg)
		if err != nil {
			return "", err
		}
		cache = filepath.Join(scratch, ".apptainer")
	}
	return cache, os.MkdirAll(cache, 0o755)
}

// Made returns existing Singularity overlays and icebath-built .sif images or cache directories on disk without creating anything.
func Made(cfg *config.Config) (overlays, images []string) {
	scratches := []string{cfg.GetPath(singularityconfig.ScratchDir)}
	if scratches[0] == "" {
		scratches = []string{filepath.Join(cfg.GetPath(terminalconfig.SandboxDir), "singularity")}
		user, ok := cfg.LookupEnv("USER")
		if !ok {
			user = "icebath"
		}
		if shared := filepath.Join("/scratch", user, "icebath-agent"); fsx.IsDir(shared) {
			scratches = append([]string{shared}, scratches...)
		}
	}
	cache := cfg.GetPath(singularityconfig.CacheDir)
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

// entries returns all icebath-prefixed entries in scratch, including overlays.
func entries(scratch string) []string {
	found, _ := filepath.Glob(filepath.Join(scratch, "icebath-*"))
	return found
}

// remember records a scratch directory for cleanup when icebath exits.
func (r *registrant) remember(scratch string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.scratches, scratch) {
		r.scratches = append(r.scratches, scratch)
	}
}

// treeBytes returns the total byte size of regular files under root, following symlinks.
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

// checkUsage logs a warning if scratch directory usage exceeds the configured threshold, caching valid results for usageTTL.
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
		// Display the threshold using the unexpanded setting text.
		log.Warn().
			Msgf("Singularity scratch disk usage (%.1fGB) exceeds threshold (%vGB).", gigabytes, cfg.Written(singularityconfig.DiskWarning))
	}
	r.mu.Lock()
	r.usage.stamp, r.usage.set, r.usage.over = time.Now(), true, over
	r.mu.Unlock()
	return over
}
