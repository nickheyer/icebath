package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".singularity"
	// Base image for instances (defaults to icebath's sandbox image if empty).
	Image = Key + ".image"
	// Directory for sandbox overlays and cached images.
	ScratchDir = Key + ".scratch_dir"
	// Directory for built .sif images.
	CacheDir = Key + ".cache_dir"
	// Scratch disk usage warning threshold in GB.
	DiskWarning = Key + ".disk_warning_gb"
)
