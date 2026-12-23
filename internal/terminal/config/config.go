package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// HalfMemory registers the host fact giving half the host memory in MB (clamped to 64 MB - 4 GB), the default cap, and returns its
// key.
func HalfMemory() string { return config.Fact("memory_half_mb", halfMemory) }

const (
	Key = "terminal"
	// Command execution backend.
	Backend = Key + ".backend"
	// Initial working directory for commands, or session directory if empty.
	Cwd = Key + ".cwd"
	// Foreground command timeout in seconds.
	Timeout = Key + ".timeout"
	// Idle environment retention duration in seconds.
	Lifetime = Key + ".lifetime_seconds"
	// Environment variable names exempt from credential filtering.
	EnvPassthrough = Key + ".env_passthrough"
	// Additional client environment variables passed to session commands.
	ClientEnvPassthrough = Key + ".client_env_passthrough"
	// Seconds a single-prompt run waits for notifying background jobs before exiting.
	OneshotWait = Key + ".oneshot_completion_wait_seconds"
	// Memory limit in MB for Linux systemd background scopes (defaults to HalfMemory).
	LocalMemoryMax = Key + ".local_memory_max_mb"
	// Profile-relative files copied into remote sandboxes.
	CredentialFiles = Key + ".credential_files"
	// Home directory mode exposed to commands.
	HomeMode = Key + ".home_mode"
	// Temporary directory for local commands.
	TempDir = Key + ".temp_dir"
	// Host directory for sandbox files.
	SandboxDir = Key + ".sandbox_dir"
	// Grace period in seconds between SIGTERM and SIGKILL for background processes.
	TermGrace = Key + ".daemon_term_grace_seconds"
	// Resource limits and persistence for container and cloud sandboxes.
	ContainerCPU        = Key + ".container_cpu"
	ContainerMemory     = Key + ".container_memory"
	ContainerDisk       = Key + ".container_disk"
	ContainerPersistent = Key + ".container_persistent"
	// Container CLI binary (docker or podman) for building and running sandboxes.
	ContainerProgram = Key + ".container_program"
	// Maximum archive size in bytes copied back from a remote sandbox.
	SyncBackMax = Key + ".sync_back_max_bytes"
	// Sudo password, or empty to prompt per session.
	SudoPassword = Key + ".sudo_password"
	// Background job notification verbosity.
	Notifications = Key + ".notifications"
	// Tenant the profile is hosted for; when set, every command runs only in a remote sandbox that serves hosted agents.
	HostedTenant = Key + ".hosted_tenant"
)

const (
	HomeAuto    = "auto"
	HomeProfile = "profile"
	HomeReal    = "real"
)

const (
	NotifyConcise = "concise"
	NotifyAll     = "all"
	NotifyResult  = "result"
	NotifyError   = "error"
	NotifyOff     = "off"
)
