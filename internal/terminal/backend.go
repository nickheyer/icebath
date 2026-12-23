package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Backend defines an execution environment registered by a backend plugin.
type Backend struct {
	// Lowercase identifier matched by the terminal.backend setting.
	Name  string
	Title string
	About string
	// Human-readable execution location for the system prompt when unprobed, such as "a Docker container (Linux)".
	Where string
	// Remote indicates that commands run on another machine.
	Remote bool
	// Container indicates an isolated root filesystem where host paths are invalid.
	Container bool
	// Isolated indicates that commands cannot reach the host, skipping approval for risky commands.
	Isolated bool
	// ServesHosted marks a remote sandbox that may run a hosted profile's commands. Its environments implement Stopper and Processor and
	// never expose their files on this computer; a hosted profile refuses every backend without it.
	ServesHosted bool
	// Bound marks a backend a call reaches by name through Terminal.Bound, such as the user's own computer for a call bound to it. The
	// terminal.backend setting never offers or chooses it, and a call bound to it never falls back to the configured backend.
	Bound bool
	// Exposed reports whether host directories are mounted into the sandbox, overriding Isolated and requiring approval for risky commands.
	Exposed func(cfg *config.Config) bool
	// Sandbox path for the profile directory when mounting profile files, or empty when host paths apply directly.
	// When HomeFor is set, this is the parent directory containing per-profile directories so files under it stay isolated.
	Home string
	// HomeFor returns the sandbox path for cfg's profile folder inside Home on persistent multi-profile backends (such as SSH hosts),
	// keeping profiles and machines isolated so sync-back never confuses files across sessions. Nil means every profile uses Home directly.
	HomeFor func(cfg *config.Config) string
	// Default starting directory when no working directory is specified (~ or an absolute path; defaults to /root).
	Cwd string
	// Environment variables containing backend credentials, stripped from all commands across all backends.
	Secrets []string
	// Environment key shared by profile sessions working in dir, or empty for per-session environments.
	Shared func(cfg *config.Config, dir string) string
	// Host directory mounted into the sandbox for dir and its sandbox mount path; empty host disables mounting.
	Mount func(cfg *config.Config, dir string) (host, sandbox string)
	// Mounts reports whether the sandbox of a session working in dir, a folder on this computer, mounts dir as its workspace, whether or
	// not dir exists now, so a session whose folder is gone would run without it. Nil means the backend never mounts the working folder.
	Mounts func(cfg *config.Config, dir string) bool
	// Unmount removes the sandboxes the backend keeps on this computer that mount host folder dir or a folder inside it, such as
	// persistent containers an earlier run created, once dir was deleted: a bind mount keeps the deleted folder, so the next command must
	// start a fresh sandbox bound to the folder made in its place. Nil means the backend keeps no such sandboxes.
	Unmount func(ctx context.Context, cfg *config.Config, dir string)
	// Sandbox path corresponding to host cwd, such as a path under ~ on a remote machine.
	Remap func(cfg *config.Config, cwd string) string
	// Kept returns the folders on this computer that still hold sandbox folders of the environment for key once its sandbox stopped,
	// such as a persistent Docker /root and /workspace, and the sandbox user's home, or nil when the sandbox keeps nothing here.
	Kept func(cfg *config.Config, key string) (binds []Mount, home string)
	// Validates configuration and prerequisites, returning *MissingError if a required local dependency is missing.
	Check func(cfg *config.Config) error
	// Inspects backend prerequisites for the Sandbox UI and Check status using a shared probe; when recent is true,
	// slow probes may return cached results a few seconds old. Falls back to Check when nil.
	Doctor func(cfg *config.Config, dir string, recent bool) ([]Check, error)
	// Prepares the backend before first use (e.g., building images), streaming progress lines to say; dir is the caller's working directory.
	Prepare func(ctx context.Context, cfg *config.Config, dir string, say func(line string)) error
	// Single-sentence summary of what Prepare does, as BackendService.Backends gives it.
	Readies string
	// Setting key for the sandbox base image, or empty if the backend does not use images.
	Image string
	// Streams indicates persistent environments reachable via a local exec command, supporting the Agent desktop.
	Streams bool
	// Returns a pending default image transition for existing sandboxes, or nil if none is pending.
	Switch func(cfg *config.Config) *Switch
	// Leaves existing sandboxes on their current image or upgrades them to the new image when approve is true, returning the chosen image.
	Decide func(cfg *config.Config, s *Switch, approve bool) (string, error)
	// Create constructs a new Environment from spec.
	Create func(ctx context.Context, spec *Spec) (Environment, error)
}

// ProfileHome returns the sandbox path for cfg's profile directory using HomeFor when set, or Home otherwise.
func (b Backend) ProfileHome(cfg *config.Config) string {
	if b.HomeFor != nil {
		return b.HomeFor(cfg)
	}
	return b.Home
}

// ProfileFolder returns a unique per-profile directory under root for persistent multi-profile hosts (using ProfileTag),
// isolating each profile and host while keeping the same path across sessions for the same profile. Backends that isolate profiles
// under Home return this from HomeFor.
func ProfileFolder(root string, cfg *config.Config) string {
	return strings.TrimRight(root, "/") + "/" + ProfileTag(cfg)
}

// ProfileTag uniquely identifies cfg's local profile on shared remote hosts using the profile name plus 12 hex digits
// hashed from the local hostname and resolved profile directory path.
func ProfileTag(cfg *config.Config) string {
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(host + "\x00" + fsx.Resolved(cfg.ProfileDir(cfg.Profile()))))
	return SafeName(cfg.Profile()) + "-" + hex.EncodeToString(sum[:])[:12]
}

// Located reports whether clean absolute sandbox path p lies within declared sandbox folder (Home or a profile folder), returning the
// matched folder prefix. Folders under ~ expand against home. When home is unknown or the folder targets another user's home, the subpath
// below ~ is matched on path-segment boundaries, returning empty if the folder is the entire home directory.
func Located(folder, home, p string) (string, bool) {
	if folder = strings.TrimSpace(folder); folder == "" || !strings.HasPrefix(p, "/") {
		return "", false
	}
	if placed, ok := rooted(folder, strings.TrimSpace(home)); ok {
		placed = path.Clean(placed)
		return placed, placed == "/" || p == placed || strings.HasPrefix(p, placed+"/")
	}
	_, below, _ := strings.Cut(folder, "/")
	if below = strings.Trim(path.Clean("/"+below), "/"); below == "" {
		return "", true
	}
	if i := strings.Index(p+"/", "/"+below+"/"); i >= 0 {
		return p[:i+1+len(below)], true
	}
	return "", false
}

// Switch describes a default image change affecting existing sandboxes.
type Switch struct {
	// Current and target images, plus sandbox names still using another image.
	Current, Target string
	Sandboxes       []string
}

// Check represents the result of a single backend prerequisite check.
type Check struct {
	OK bool
	// Short name of the checked component, such as "Docker daemon".
	Label string
	// Short status label, such as "Running" or "Not set".
	State string
	// Detailed finding sentence, or empty when State is self-explanatory.
	Detail string
	// User-facing remediation instructions when OK is false.
	Fix string
	// Config setting key to resolve the issue, or empty for external fixes.
	Setting string
}

// Spec configures a new Environment instance.
type Spec struct {
	// Parent Terminal managing process supervision and lifecycle.
	Terminal *Terminal
	// Profile configuration for the environment.
	Config *config.Config
	// Profile directory path.
	Dir string
	// Session or profile-wide cache key, safe for sandbox naming via SafeName.
	Key string
	// Target session ID (empty selects a profile-shared environment).
	Session string
	// Initial working directory for commands.
	Cwd string
	// Host directory mounted into the sandbox, or empty if unmounted.
	HostCwd string
	// Host project directory for loading project-local skills, or empty if none.
	Folder string
	// Default command execution timeout.
	Timeout time.Duration
	// Probe marks temporary environments created solely for inspection and torn down immediately.
	Probe bool
	// Foreign marks an environment on another person's computer, such as a bound backend's (the user's own computer for a call bound to
	// it): a shell built for it takes no variable this machine supplies (ShellOptions.Foreign).
	Foreign bool
}

// Environment represents an active shell, sandbox, or machine for a session or profile.
type Environment interface {
	Execute(ctx context.Context, command string, opts Exec) (*Result, error)
	// Cleanup removes environment resources; force deletes persistent sandboxes.
	Cleanup(force bool) error
	Backend() string
	// Cwd returns the starting directory for the next command.
	Cwd() string
	SetCwd(cwd string)
	// TempDir returns the sandbox directory for temporary environment files.
	TempDir() string
	// Mount returns the mounted host path and its sandbox path, or empty strings if unmounted.
	Mount() (host, sandbox string)
	// SandboxHome returns the sandbox user's home directory if declared by the backend.
	SandboxHome() string
	// Persistent reports whether environment state survives across sessions.
	Persistent() bool
	// SessionScoped reports whether the environment is bound to a single session.
	SessionScoped() bool
	// HostFiles reports whether file tools can access environment files directly on the host.
	HostFiles() bool
	// FetchFile copies a regular file up to max bytes from the environment to local.
	FetchFile(ctx context.Context, remote, local string, max int) error
	// FetchRealpath resolves remote inside the environment, returning empty on failure.
	FetchRealpath(ctx context.Context, remote string) string
}

// Exec configures a single command execution.
type Exec struct {
	// Working directory for the command; defaults to the environment's current directory.
	Cwd string
	// Execution timeout; defaults to the environment timeout when zero.
	Timeout time.Duration
	// Standard input text (nil omits stdin).
	Stdin *string
	// Raw skips background-command rewriting for pre-sanitized scripts.
	Raw bool
	// Maximum output characters retained (head and tail); zero retains all output.
	Limit int
	// File path to receive full output once it exceeds Limit.
	Spill string
	// Profile name for which tracked secrets are masked from streamed output.
	Profile string
	// Yield reports whether the user requested moving the command to the background.
	Yield func() bool
	// Handoff moves a running command to the background with output so far; held is the unmasked trailing buffer reserved for the background reader.
	Handoff func(p Proc, output, held string) *Result
	// Per-command environment overrides applied after sourcing the session snapshot; empty values unset the variable.
	Env map[string]string
	// Session ID for which the export snapshot is sourced and updated; empty uses the environment default.
	Session string
	// CwdFallback runs the command in the nearest usable ancestor when its working directory is gone, reporting it in Result.Fallback.
	// Only the terminal tool's own commands in the session folder set it, since the result tells the model; any other caller fails at cd
	// with exit 126, because a relative path would silently resolve against the ancestor and reach a different file.
	CwdFallback bool
}

// Fallback reports that a command ran somewhere other than the working directory it asked for.
type Fallback struct {
	Requested string
	Used      string
}

// Result describes the outcome of a command execution.
type Result struct {
	Output string
	Code   int
	// Ending working directory, or empty if unreported.
	Cwd string
	// Exit codes of the commands in the last pipeline.
	Pipeline []int
	// Total characters written and the spillover file path when output exceeded Limit.
	Total   int
	Spilled string
	// TimedOut and Interrupted indicate timeout expiration or cancellation.
	TimedOut    bool
	Interrupted bool
	// Recreated indicates the sandbox was missing and recreated during execution.
	Recreated bool
	// StdinError describes why writing to stdin failed.
	StdinError string
	// Background job ID if the command yielded to the background.
	Yielded string
	Pid     int
	// Sudo diagnostic lines matched in raw output within the visible window before masking.
	Signals []string
	// Working directory the command fell back to because the one it asked for is gone, or nil.
	Fallback *Fallback
	// Values extracted from closing marker lines stripped from raw output, keyed by marker.
	controls map[string]*string
}

// Proc represents a running command process.
type Proc interface {
	// Poll returns the exit code and true once the process exits.
	Poll() (int, bool)
	Kill() error
	// Wait blocks up to timeout (or indefinitely if zero) and returns the exit code.
	Wait(timeout time.Duration) (int, error)
	// Output returns the merged stdout/stderr read pipe.
	Output() *os.File
	Pid() int
}

// Spawner is an Environment that runs commands as local host processes.
type Spawner interface {
	// Command builds a background execution Command for script in dir using the user's shell and environment.
	Command(ctx context.Context, script, dir string) (Command, error)
}

// Command specifies the arguments, working directory, and environment for a process.
type Command struct {
	Argv []string
	Dir  string
	Env  []string
}

// Streamer is an Environment reachable via a local command prefix for streaming and port forwarding.
type Streamer interface {
	// ExecPrefix returns local command arguments to run a command inside the environment as user.
	ExecPrefix(user string, interactive bool) ([]string, error)
	// ExecEnv returns local environment variables required by the ExecPrefix client (e.g., Docker host or SSH agent socket).
	ExecEnv() map[string]string
}

// Joiner is a Streamer that joins arguments into a single line for a remote login shell.
type Joiner interface {
	ShellJoined() bool
}

// Boxed is an Environment backed by a local container runtime.
type Boxed interface {
	// Box returns the container ID (empty if unstarted) and the runtime executable name.
	Box() (id, program string)
}

// Recoverer is an Environment that can recreate a sandbox removed externally.
type Recoverer interface {
	RecoverGone(ctx context.Context, output string) bool
}

// Sudoer is an Environment that can probe passwordless sudo inside the sandbox.
type Sudoer interface {
	SudoWithoutPassword(ctx context.Context) bool
}

// Stopper is a persistent sandbox stopped rather than removed when idle.
type Stopper interface {
	StopIdle() error
}

// CleanupWaiter is an Environment with asynchronous cleanup that can be awaited on exit.
type CleanupWaiter interface {
	WaitCleanup(timeout time.Duration)
}

// ConnectionError indicates a backend infrastructure failure rather than a command error.
type ConnectionError struct {
	Reason string
	// Guidance for the model on how to recover.
	Hint string
}

const connectionHint = "This is an infrastructure failure, not a command failure. Verify the backend is reachable (network, service running, " +
	"credentials), then retry the same command. Recovery is automatic once the backend is back."

func NewConnectionError(reason, hint string) *ConnectionError {
	if hint == "" {
		hint = connectionHint
	}
	return &ConnectionError{Reason: reason, Hint: hint}
}

func (e *ConnectionError) Error() string { return e.Reason }

// MissingError indicates a required backend SDK or helper binary is missing.
type MissingError struct {
	Reason string
}

func (e *MissingError) Error() string { return e.Reason }

// FetchError indicates a failure copying a file from an environment.
type FetchError struct {
	Reason string
	// TooLarge reports that the file exceeds the size limit the caller set, so the caller can say so in its own words.
	TooLarge bool
}

func (e *FetchError) Error() string { return e.Reason }
