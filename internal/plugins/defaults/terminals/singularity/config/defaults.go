package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: terminalconfig.Key,
		Title:  "Singularity/Apptainer",
		About:  "A rootless Apptainer or Singularity container",
		Order:  70,
		Settings: []config.Setting{
			{Key: Image, Title: "Image", About: "Base image for new sandboxes.",
				Help: "Use a registry image, .sif file, or another Apptainer-supported source.", Default: "docker://" + sandbox.Image},
			{Key: ScratchDir, Title: "Scratch", About: "Folder for sandbox overlays and cached images.",
				Help: "Leave empty to use /scratch if writable, otherwise the Sandboxes folder.", Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathFolder}, Env: []string{"TERMINAL_SCRATCH_DIR"}, Advanced: true},
			{Key: CacheDir, Title: "Cache", About: "Cache folder for .sif images built from registry images.",
				Help: "Leave empty to use the scratch folder.", Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathFolder}, Env: []string{"APPTAINER_CACHEDIR"}, Advanced: true},
			{Key: DiskWarning, Title: "Disk warning", About: "Warn when sandbox storage in the scratch folder exceeds this size.", Default: 500.0,
				Counts: "GB", Env: []string{"TERMINAL_DISK_WARNING_GB"}, Advanced: true},
		},
	}})
}
