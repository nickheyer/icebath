package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".docker"
	// Base image for new containers.
	Image = Key + ".image"
	// Replace containers using a different image even when using the default image.
	ImagePinned = Key + ".image_pinned"
	// Host:container volume mounts.
	Volumes = Key + ".volumes"
	// Mount the session working directory at /workspace.
	MountCwd = Key + ".mount_cwd_to_workspace"
	// Host environment variables to forward into the container.
	ForwardEnv = Key + ".forward_env"
	// Environment variables to set inside the container.
	Env = Key + ".env"
	// Run the container as the host user's UID and GID.
	RunAsHostUser = Key + ".run_as_host_user"
	// Additional flags passed to docker run.
	ExtraArgs = Key + ".extra_args"
	// Size of /dev/shm.
	ShmSize = Key + ".shm_size"
	// Allow network access inside the container.
	Network = Key + ".network"
	// Reuse existing containers across icebath runs.
	PersistAcrossProcesses = Key + ".persist_across_processes"
	// Shared container name across profiles.
	SharedContainerKey = Key + ".shared_container_key"
	// Remove stopped containers from earlier runs.
	OrphanReaper = Key + ".orphan_reaper"
	// Omit --init and no-new-privileges for Snap-installed Docker.
	SnapCompat = Key + ".snap_compat"
)
