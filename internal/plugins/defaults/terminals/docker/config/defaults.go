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
		Title:  "Docker",
		About:  "A locked-down Docker or Podman container on this computer",
		Order:  20,
		Settings: []config.Setting{
			{Key: Image, Title: "Image", About: "Base image for new sandboxes.",
				Help: "The default builds an icebath image when first used.", Default: sandbox.Image,
				Env: []string{"TERMINAL_DOCKER_IMAGE"}},
			{Key: Network, Title: "Network", About: "Allow network access from the sandbox.", Help: "Disable to block all sandbox network access.",
				Default: true, Env: []string{"TERMINAL_DOCKER_NETWORK"}},
			{Key: MountCwd, Title: "Mount workspace", About: "Mount the session working folder at /workspace.",
				Help: "Risky commands require approval because the sandbox can access your files.", Default: false,
				Env: []string{"TERMINAL_DOCKER_MOUNT_CWD_TO_WORKSPACE"}},
			{Key: Volumes, Title: "Volumes", About: "Host folders to mount in the sandbox.",
				Help: "Use host:container paths.", Default: []string{}, Split: config.SplitLines, Env: []string{"TERMINAL_DOCKER_VOLUMES"}},
			{Key: ForwardEnv, Title: "Forwarded variables", About: "Environment variables to pass into the sandbox.",
				Help: "Enter names only; values come from your environment.", Default: []string{}, Env: []string{"TERMINAL_DOCKER_FORWARD_ENV"}},
			{Key: Env, Title: "Variables", About: "Environment variables to set inside the sandbox.", Default: map[string]any{}, Env: []string{"TERMINAL_DOCKER_ENV"},
				Entry: &config.Entry{Noun: "variable", Name: "Name", Fields: []config.Setting{
					{Title: "Value", About: "Variable value.", Default: ""},
				}}},
			{Key: RunAsHostUser, Title: "User", About: "Run commands in the sandbox as your own user instead of root.", Default: false,
				Env: []string{"TERMINAL_DOCKER_RUN_AS_HOST_USER"}},
			{Key: PersistAcrossProcesses, Title: "Reuse", About: "Keep sandboxes running for reuse after icebath restarts.",
				Default: true, Env: []string{"TERMINAL_DOCKER_PERSIST_ACROSS_PROCESSES"}},
			{Key: ImagePinned, Title: "Pin image", About: "Replace sandboxes using a different image, even when using the default image.",
				Help: "Disable to keep existing sandboxes until you explicitly choose an image.", Default: false, Env: []string{"TERMINAL_DOCKER_IMAGE_PINNED"},
				Advanced: true},
			{Key: SharedContainerKey, Title: "Shared sandbox", About: "Shared sandbox name for sessions across profiles.",
				Help: "Without persistent sandbox files, each session gets a separate sandbox.", Default: "", Empty: true,
				Env: []string{"TERMINAL_DOCKER_SHARED_CONTAINER_KEY"}, Advanced: true},
			{Key: ShmSize, Title: "Shared memory", About: "Sandbox shared memory size.", Help: "Use a number with k, m, or g. Leave empty for the Docker default.", Default: "1g",
				Empty: true, Env: []string{"TERMINAL_DOCKER_SHM_SIZE"}, Advanced: true},
			{Key: ExtraArgs, Title: "Flags", About: "Flags added to the docker run command.", Default: []string{}, Env: []string{"TERMINAL_DOCKER_EXTRA_ARGS"},
				Split: config.SplitArgs, Advanced: true},
			{Key: OrphanReaper, Title: "Cleanup", About: "Remove sandboxes left over from earlier runs.", Default: true,
				Env: []string{"TERMINAL_DOCKER_ORPHAN_REAPER"}, Advanced: true},
			{Key: SnapCompat, Title: "Snap compatibility", About: "Enable compatibility with Docker installed through Snap.",
				Help: "Runs the sandbox without --init and without no-new-privileges.", Default: false, Env: []string{"TERMINAL_DOCKER_SNAP_COMPAT"},
				Advanced: true},
		},
	}})
}
