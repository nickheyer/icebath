package security

import (
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	dockerconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/profile"
	"github.com/nickheyer/icebath/v2/internal/security"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

type checks struct{}

// What lets the Docker sandbox of a profile out of its box: folders of keys or the whole computer mounted in, the Docker socket, flags
// that give it the rights of the computer, and keys passed in; and the Docker socket of the computer within reach of icebath's container
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "docker.mounts", Title: "Folders the sandbox sees", Run: mounts},
		{Name: "docker.flags", Title: "Rights of the sandbox", Run: flags},
		{Name: "docker.forward", Title: "Keys the sandbox is given", Run: forward},
		{Name: "docker.socket", Title: "Docker socket in the container", Global: true, Run: socket},
	}
}

// Longest a look at whether a socket of the daemon takes a connection waits
const dialWait = 2 * time.Second

// Whether icebath, in a container, can drive the Docker daemon of the computer through a socket mounted into it: anyone who drives the
// agent then starts containers with every right of the computer
func socket(ctx context.Context, _ *config.Config) ([]security.Finding, error) {
	if !proc.Contained() {
		return nil, nil
	}
	var reached []string
	for _, path := range profile.Sockets() {
		if info, err := os.Stat(path); err != nil || info.Mode()&fs.ModeSocket == 0 {
			continue
		}
		if conn, err := httpx.Dialing(&net.Dialer{Timeout: dialWait})(ctx, "unix", path); err == nil {
			conn.Close()
			reached = append(reached, path)
		}
	}
	if len(reached) == 0 {
		return nil, nil
	}
	return []security.Finding{{Key: "reached", Severity: security.High, Title: "icebath can drive the Docker daemon of the computer",
		About: "The socket " + strings.Join(reached, ", ") + " is mounted into icebath's container and the account icebath works as can use it, " +
			"so a command the agent was tricked into starts a container with every right of the computer.",
		Fix: "Mount the socket only while the Docker sandbox is where commands run, or put a proxy that lets through only what the sandbox " +
			"needs between them, such as docker-socket-proxy, and point DOCKER_HOST at it."}}, nil
}

// Whether the commands of the profile run in the Docker sandbox, the only time what it is given matters
func used(cfg *config.Config) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)), "docker")
}

// Takes the items of a list setting out, keeping the rest as they are written
func without(cfg *config.Config, key string, listed, gone []string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		kept := slices.DeleteFunc(slices.Clone(listed), func(item string) bool { return slices.Contains(gone, item) })
		if err := cfg.Set(key, kept); err != nil {
			return "", err
		}
		return "Took " + strings.Join(gone, ", ") + " out. New sandboxes start without them.", nil
	}
}

// Folders of this computer that hold keys, as places under the home folder
var keyFolders = []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".azure", filepath.Join(".config", "gcloud"), filepath.Join(".config", "gh")}

// Sockets of the Docker daemon, through which a container starts others with every right of the computer
var sockets = []string{"/var/run/docker.sock", "/run/docker.sock", "//./pipe/docker_engine", `\\.\pipe\docker_engine`}

// Folder of this computer a volume mounts, as written before its first colon that ends no drive letter
func hostOf(volume string) string {
	volume = strings.TrimSpace(volume)
	at := strings.Index(volume, ":")
	if at == 1 && len(volume) > 2 && (volume[2] == '\\' || volume[2] == '/') {
		if next := strings.Index(volume[2:], ":"); next >= 0 {
			return volume[:2+next]
		}
		return volume
	}
	if at < 0 {
		return volume
	}
	return volume[:at]
}

// Volumes that hand the sandbox the Docker socket, the whole computer or the home folder, or the folders that hold keys, icebath's own
// among them: a command the agent was tricked into reads them, or with the socket starts a container with every right of the computer
func mounts(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !used(cfg) {
		return nil, nil
	}
	listed := cfg.GetStringSlice(dockerconfig.Volumes)
	home, _ := os.UserHomeDir()
	var socket, wide, keys []string
	for _, volume := range listed {
		host := hostOf(volume)
		path := fsx.Resolved(fsx.ExpandHome(host))
		switch {
		case slices.Contains(sockets, host) || slices.Contains(sockets, path):
			socket = append(socket, volume)
		case filepath.Dir(path) == path || home != "" && fsx.Within(fsx.Resolved(home), path):
			wide = append(wide, volume)
		case fsx.Within(path, fsx.Resolved(cfg.Dir())) || fsx.Within(fsx.Resolved(cfg.Dir()), path) ||
			home != "" && slices.ContainsFunc(keyFolders, func(folder string) bool { return fsx.Within(path, filepath.Join(home, folder)) }):
			keys = append(keys, volume)
		}
	}
	var out []security.Finding
	if len(socket) > 0 {
		out = append(out, security.Finding{Key: "socket", Severity: security.Critical, Title: "The sandbox is handed the Docker socket",
			About: "Through it a command in the sandbox starts containers of its own with every right of this computer, so the sandbox holds " +
				"nothing in.",
			Fix:     "Take " + strings.Join(socket, ", ") + " out of Volumes in the settings of the Docker sandbox.",
			Repairs: "Takes " + strings.Join(socket, ", ") + " out of Volumes.", Repair: without(cfg, dockerconfig.Volumes, listed, socket)})
	}
	if len(wide) > 0 {
		out = append(out, security.Finding{Key: "wide", Severity: security.High, Title: "The sandbox sees the whole computer or your home folder",
			About: "Volumes mounts " + strings.Join(wide, ", ") + ", so a command in the sandbox reads and changes your files and keys as " +
				"if no sandbox were there.",
			Fix:     "Mount only the folders the work needs in Volumes of the settings of the Docker sandbox.",
			Repairs: "Takes " + strings.Join(wide, ", ") + " out of Volumes.", Repair: without(cfg, dockerconfig.Volumes, listed, wide)})
	}
	if len(keys) > 0 {
		out = append(out, security.Finding{Key: "keys", Severity: security.High, Title: "The sandbox sees folders of keys",
			About: "Volumes mounts " + strings.Join(keys, ", ") + ", folders that hold SSH, cloud or icebath keys, which a command in the " +
				"sandbox reads and sends anywhere.",
			Fix:     "Take them out of Volumes in the settings of the Docker sandbox, and hand the sandbox a key made for it alone.",
			Repairs: "Takes " + strings.Join(keys, ", ") + " out of Volumes.", Repair: without(cfg, dockerconfig.Volumes, listed, keys)})
	}
	return out, nil
}

// Flags of docker run that give the sandbox the rights of the computer, with a value after them or joined by an equals sign
var escaping = regexp.MustCompile(`(?i)^(?:--privileged(?:=true)?|--(?:pid|net|network|ipc|uts|userns|cgroupns)=host|` +
	`--cap-add=(?:all|sys_admin|sys_module|sys_ptrace|sys_rawio|dac_read_search|net_admin)|--device=.*|` +
	`--security-opt=(?:seccomp[=:]unconfined|apparmor[=:]unconfined|label[=:]disable|no-new-privileges[=:]false))$`)

// Flags that take their value as the next word
var valued = []string{"--pid", "--net", "--network", "--ipc", "--uts", "--userns", "--cgroupns", "--cap-add", "--device", "--security-opt"}

// Flags added to docker run that take the sandbox's walls down: the privileged mode, the namespaces of the computer, rights of its kernel,
// its devices, or its confinement turned off
func flags(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !used(cfg) {
		return nil, nil
	}
	listed := cfg.GetStringSlice(dockerconfig.ExtraArgs)
	var gone []string
	kept := []string{}
	for i := 0; i < len(listed); i++ {
		flag := strings.TrimSpace(listed[i])
		if slices.Contains(valued, strings.ToLower(flag)) && i+1 < len(listed) {
			if escaping.MatchString(flag + "=" + strings.TrimSpace(listed[i+1])) {
				gone = append(gone, listed[i], listed[i+1])
			} else {
				kept = append(kept, listed[i], listed[i+1])
			}
			i++
			continue
		}
		if escaping.MatchString(flag) {
			gone = append(gone, listed[i])
			continue
		}
		kept = append(kept, listed[i])
	}
	if len(gone) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Critical, Title: "Flags of the sandbox take its walls down",
		About: "Flags of the Docker sandbox hold " + strings.Join(gone, " ") + ", which give a command in it the rights of this computer, " +
			"so the agent's commands are as free there as outside it.",
		Fix:     "Take those out of Flags in the settings of the Docker sandbox.",
		Repairs: "Takes " + strings.Join(gone, " ") + " out of Flags.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(dockerconfig.ExtraArgs, kept); err != nil {
				return "", err
			}
			return "Took " + strings.Join(gone, " ") + " out of Flags. New sandboxes start without them.", nil
		}}}, nil
}

// Words in the name of a variable that holds a secret
var secretName = regexp.MustCompile(`(?i)(?:^|_)(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PWD|CREDENTIALS?|AUTH|SESSION|COOKIE)(?:_|$)`)

// Variables of keys passed into the sandbox, which every command in it reads and can send anywhere
func forward(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !used(cfg) {
		return nil, nil
	}
	listed := cfg.GetStringSlice(dockerconfig.ForwardEnv)
	var keys []string
	for _, name := range listed {
		if name = strings.TrimSpace(name); config.Credential(name) || secretName.MatchString(name) {
			keys = append(keys, name)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "The sandbox is handed " + strings.Join(keys, ", "),
		About: "Forwarded passes these variables into the Docker sandbox, so a command the agent was tricked into there reads the keys and " +
			"sends them anywhere.",
		Fix:     "Take them out of Forwarded, and give the sandbox keys made for it alone in Variables.",
		Repairs: "Takes " + strings.Join(keys, ", ") + " out of Forwarded.", Repair: without(cfg, dockerconfig.ForwardEnv, listed, keys)}}, nil
}
