package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config, backends func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Sandbox",
		About: "Where the agent's commands run",
		Group: config.GroupAbilities,
		Order: 20,
		Settings: []config.Setting{
			{Key: Backend, Title: "Place", About: "Which computer or sandbox the agent's commands run in.", Default: "local",
				Env: []string{"TERMINAL_ENV"}, OptionsOf: backends, Slash: "sandbox", Custom: true},
			{Key: Cwd, Title: "Folder", About: "The folder that the agent's commands start in.",
				Help:    "Empty starts them in the session's folder. The path is read where commands run, so over SSH ~ is the remote home.",
				Default: "", Empty: true,
				Env: []string{"TERMINAL_CWD"}},
			{Key: HomeMode, Title: "Home", About: "Which home folder the agent's commands see.", Default: HomeAuto, Env: []string{"TERMINAL_HOME_MODE"},
				Options: config.Options(
					config.Option{Value: HomeAuto, Title: "Automatic", About: "The profile's home when icebath runs in a container, else yours"},
					config.Option{Value: HomeProfile, Title: "Profile", About: "A home folder kept in the profile's folder"},
					config.Option{Value: HomeReal, Title: "Yours", About: "Your own home folder"},
				)},
			{Key: ContainerPersistent, Title: "Persist", About: "Keep the files of a sandbox from one session to the next.", Default: true,
				Env: []string{"TERMINAL_CONTAINER_PERSISTENT"}},
			{Key: Notifications, Title: "Notices", About: "What you are told when a background command prints output or ends.",
				Default: NotifyConcise, Options: config.Options(
					config.Option{Value: NotifyConcise, Title: "Short", About: "A short summary when the command ends"},
					config.Option{Value: NotifyAll, Title: "All", About: "Every update, with its output"},
					config.Option{Value: NotifyResult, Title: "Result", About: "Only the final result"},
					config.Option{Value: NotifyError, Title: "Errors", About: "Only when the command fails"},
					config.Option{Value: NotifyOff, Title: "Off", About: "No notices, for you or the agent"},
				)},
			{Key: SudoPassword, Title: "Sudo", About: "Your password for sudo in the agent's commands, installs and restarts.",
				Help:    "When none is kept, you are asked once per session in it, or at your icebath terminals for work with no session to ask in.",
				Default: "", Env: []string{"SUDO_PASSWORD"}, Secret: true},
			{Key: EnvPassthrough, Title: "Passthrough", About: "Variables from your environment that commands may see although they look secret.",
				Help: "API keys of your providers are refused here.", Default: []string{}, Env: []string{"TERMINAL_ENV_PASSTHROUGH"}},
			{Key: ClientEnvPassthrough, Title: "Client", About: "Variables copied from the terminal you connect from into the commands of its sessions.",
				Help: "PATH and the variables of virtualenvs, Go, Rust, Java, Conda, Node and pyenv come along anyway. " +
					"Secrets are filtered out.", Default: []string{}, Apply: config.NewSessions, Advanced: true},
			{Key: CredentialFiles, Title: "Files", About: "Files in the profile's folder that are copied into remote sandboxes.",
				Help: "Paths relative to the profile's folder.", Default: []string{}, Split: config.SplitLines, Advanced: true},
			{Key: Timeout, Title: "Timeout", About: "How long a command may run when the agent sets no limit of its own.",
				Default: 3 * time.Minute, Min: config.Bound(time.Second), Env: []string{"TERMINAL_TIMEOUT"}, Advanced: true},
			{Key: Lifetime, Title: "Idle", About: "How long an unused shell or sandbox is kept before it is shut down.",
				Default: 5 * time.Minute, Min: config.Bound(0), Env: []string{"TERMINAL_LIFETIME_SECONDS"}, Advanced: true},
			{Key: TermGrace, Title: "Grace", About: "How long a background process asked to stop gets before it is killed.",
				Default: 2 * time.Second, Env: []string{"TERMINAL_DAEMON_TERM_GRACE_SECONDS"}, Advanced: true},
			{Key: OneshotWait, Title: "Linger", About: "How long a single-question run waits for background commands to finish.",
				Help: "Only commands that report when they end are waited for.", Default: 10 * time.Minute, Advanced: true},
			{Key: ContainerCPU, Title: "CPUs", About: "How many CPU cores a container or cloud sandbox gets.", Default: 1.0, Counts: "cores",
				Empty: true, Env: []string{"TERMINAL_CONTAINER_CPU"}, Advanced: true},
			{Key: ContainerMemory, Title: "Memory", About: "How much memory a container or cloud sandbox gets.", Default: 5120, Counts: "MB",
				Empty: true, Least: config.Num(1), Env: []string{"TERMINAL_CONTAINER_MEMORY"}, Advanced: true},
			{Key: ContainerDisk, Title: "Disk", About: "How much disk a container or cloud sandbox gets.", Default: 51200, Counts: "MB",
				Empty: true, Least: config.Num(1), Env: []string{"TERMINAL_CONTAINER_DISK"}, Advanced: true},
			{Key: LocalMemoryMax, Title: "Cap", About: "The most memory that one background command may use.",
				Help: "Applies when icebath runs as a systemd service on Linux.", Default: 0, Empty: true, Follows: HalfMemory, Counts: "MB",
				Least: config.Num(64), Env: []string{"TERMINAL_LOCAL_MEMORY_MAX_MB"}, Advanced: true},
			{Key: SyncBackMax, Title: "Copyback", About: "The largest archive of files copied back from a remote sandbox.",
				Help: "A larger archive is not copied back.", Default: int64(2 << 30), Counts: config.Bytes, Advanced: true},
			{Key: TempDir, Title: "Temp", About: "The folder that commands on this computer use for temporary files.", Default: "",
				Empty: true, Path: &config.Path{Kind: config.PathFolder, Exists: true}, Env: []string{"TERMINAL_TEMP_DIR"},
				Advanced: true},
			{Key: SandboxDir, Title: "Sandboxes", About: "The folder of this computer where sandbox files are kept.", Default: "sandboxes",
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Env: []string{"TERMINAL_SANDBOX_DIR"}, Advanced: true},
			{Key: ContainerProgram, Title: "Engine", About: "The docker or podman program that runs and builds container sandboxes.",
				Help: "Empty finds docker, then podman, on PATH and in the usual places.",
				Path: &config.Path{Kind: config.PathProgram, Exists: true}, Default: "", Empty: true, Env: []string{"ICEBATH_DOCKER_BINARY"},
				Advanced: true},
		},
	}})
}
