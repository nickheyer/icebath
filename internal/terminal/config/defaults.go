package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config, backends func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Sandbox",
		About: "Environment for agent commands",
		Group: config.GroupAbilities,
		Order: 20,
		Settings: []config.Setting{
			{Key: Backend, Title: "Place", About: "Computer or sandbox used to run commands.", Default: "local",
				Env: []string{"TERMINAL_ENV"}, OptionsOf: backends, Slash: "sandbox", Custom: true,
				Domain: &config.Domain{
					Domain:  "terminal",
					Service: "icebath.terminal.v1.BackendService",
					RPCs:    []string{"Backends", "Prepare", "Use"},
					Label:   "Sandbox",
				}},
			{Key: Cwd, Title: "Folder", About: "Working folder for commands.",
				Help:    "Leave blank to use the session folder.",
				Default: "", Empty: true,
				Env: []string{"TERMINAL_CWD"}},
			{Key: HomeMode, Title: "Home", About: "Home folder available to commands.", Default: HomeAuto, Env: []string{"TERMINAL_HOME_MODE"},
				Options: config.Options(
					config.Option{Value: HomeAuto, Title: "Automatic", About: "Profile home in containers, your home otherwise"},
					config.Option{Value: HomeProfile, Title: "Profile", About: "Separate home folder stored in the profile"},
					config.Option{Value: HomeReal, Title: "Yours", About: "Your own home folder"},
				)},
			{Key: ContainerPersistent, Title: "Persist", About: "Keep sandbox files between sessions.", Default: true,
				Env: []string{"TERMINAL_CONTAINER_PERSISTENT"}},
			{Key: Notifications, Title: "Notices", About: "Notifications for background command output and completion.",
				Default: NotifyConcise, Options: config.Options(
					config.Option{Value: NotifyConcise, Title: "Short", About: "A short summary when the command ends"},
					config.Option{Value: NotifyAll, Title: "All", About: "Every update, including output"},
					config.Option{Value: NotifyResult, Title: "Result", About: "Only the final result"},
					config.Option{Value: NotifyError, Title: "Errors", About: "Only when the command fails"},
					config.Option{Value: NotifyOff, Title: "Off", About: "No notices, for you or the agent"},
				)},
			{Key: SudoPassword, Title: "Sudo", About: "Password for sudo commands, installs and restarts.",
				Help:    "Leave blank to prompt per session.",
				Default: "", Env: []string{"SUDO_PASSWORD"}, Secret: true},
			{Key: EnvPassthrough, Title: "Passthrough", About: "Environment variables allowed through secret filtering.",
				Help: "Provider API keys are refused here.", Default: []string{}, Env: []string{"TERMINAL_ENV_PASSTHROUGH"}},
			{Key: ClientEnvPassthrough, Title: "Client", About: "Extra client environment variables passed to commands.",
				Help: "Common toolchain variables are passed automatically, and secrets are filtered.", Default: []string{}, Apply: config.NewSessions, Advanced: true},
			{Key: CredentialFiles, Title: "Files", About: "Files in the profile folder copied into remote sandboxes.",
				Help: "Paths relative to the profile folder.", Default: []string{}, Split: config.SplitLines, Advanced: true},
			{Key: Timeout, Title: "Timeout", About: "Default time limit for a command.",
				Default: 3 * time.Minute, Min: config.Bound(time.Second), Env: []string{"TERMINAL_TIMEOUT"}, Advanced: true},
			{Key: Lifetime, Title: "Idle", About: "Idle time before shutting down an unused shell or sandbox.",
				Default: 5 * time.Minute, Min: config.Bound(0), Env: []string{"TERMINAL_LIFETIME_SECONDS"}, Advanced: true},
			{Key: TermGrace, Title: "Grace", About: "How long a background process gets to stop before being killed.",
				Default: 2 * time.Second, Env: []string{"TERMINAL_DAEMON_TERM_GRACE_SECONDS"}, Advanced: true},
			{Key: OneshotWait, Title: "Linger", About: "How long a single-question run waits for background commands to finish.",
				Help: "Only applies to commands that report their exit.", Default: 10 * time.Minute, Advanced: true},
			{Key: ContainerCPU, Title: "CPUs", About: "Number of CPU cores for a container or cloud sandbox.", Default: 1.0, Counts: "cores",
				Empty: true, Env: []string{"TERMINAL_CONTAINER_CPU"}, Advanced: true},
			{Key: ContainerMemory, Title: "Memory", About: "Memory limit for a container or cloud sandbox.", Default: 5120, Counts: "MB",
				Empty: true, Least: config.Num(1), Env: []string{"TERMINAL_CONTAINER_MEMORY"}, Advanced: true},
			{Key: ContainerDisk, Title: "Disk", About: "Disk space for a container or cloud sandbox.", Default: 51200, Counts: "MB",
				Empty: true, Least: config.Num(1), Env: []string{"TERMINAL_CONTAINER_DISK"}, Advanced: true},
			{Key: LocalMemoryMax, Title: "Cap", About: "Maximum memory per background command.",
				Help: "Applies when icebath runs as a systemd service on Linux.", Default: 0, Empty: true, Follows: HalfMemory(), Counts: "MB",
				Least: config.Num(64), Env: []string{"TERMINAL_LOCAL_MEMORY_MAX_MB"}, Advanced: true},
			{Key: SyncBackMax, Title: "Copyback", About: "Maximum size of an archive copied from a remote sandbox.",
				Help: "A larger archive is not copied back.", Default: int64(2 << 30), Counts: config.Bytes, Advanced: true},
			{Key: TempDir, Title: "Temp", About: "Folder used by local commands for temporary files.", Default: "",
				Empty: true, Path: &config.Path{Kind: config.PathFolder, Exists: true}, Env: []string{"TERMINAL_TEMP_DIR"},
				Advanced: true},
			{Key: SandboxDir, Title: "Sandboxes", About: "Local folder for sandbox files.", Default: "sandboxes",
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Env: []string{"TERMINAL_SANDBOX_DIR"}, Advanced: true},
			{Key: HostedTenant, Title: "Tenant", About: "Tenant this profile is hosted for, which keeps every command in a remote sandbox.",
				Help: "Leave blank on your own computer. When set, this profile's commands, code and files run only in a sandbox that " +
					"supports hosting, never on this computer.",
				Default: "", Empty: true, Env: []string{"TERMINAL_HOSTED_TENANT"}, Advanced: true},
			{Key: ContainerProgram, Title: "Engine", About: "Docker or Podman executable for container sandboxes.",
				Help: "Leave blank to search PATH and standard locations for docker or podman.",
				Path: &config.Path{Kind: config.PathProgram, Exists: true}, Default: "", Empty: true, Env: []string{"ICEBATH_DOCKER_BINARY"},
				Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "SUDO_PASSWORD"}}})
}
