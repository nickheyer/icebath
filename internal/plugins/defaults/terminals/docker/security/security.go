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
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/profile"
	"github.com/lotekrelay/icebath/v2/internal/security"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

type checks struct{}

// Register adds Docker sandbox security checks.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "docker.mounts", Title: "Sandbox folder mounts", Run: mounts},
		{Name: "docker.flags", Title: "Sandbox privilege flags", Run: flags},
		{Name: "docker.forward", Title: "Forwarded environment secrets", Run: forward},
		{Name: "docker.socket", Title: "Mounted Docker socket", Global: true, Run: socket},
	}
}

// Timeout when probing a mounted Docker socket.
const dialWait = 2 * time.Second

// socket checks whether icebath inside a container can access a host Docker or Podman socket.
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
	return []security.Finding{{Key: "reached", Severity: security.High, Title: "icebath can access the host Docker daemon",
		About: "The socket " + strings.Join(reached, ", ") + " is mounted inside the container and accessible, allowing sandboxed or agent " +
			"commands to launch privileged host containers.",
		Fix: "Mount the socket only when using the Docker backend, or route it through a restricted proxy such as docker-socket-proxy " +
			"via DOCKER_HOST."}}, nil
}

// used reports whether the profile uses the Docker sandbox backend.
func used(cfg *config.Config) bool {
	return strings.EqualFold(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)), "docker")
}

// without returns a repair function that removes entries from a list setting.
func without(cfg *config.Config, key string, listed, gone []string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		kept := slices.DeleteFunc(slices.Clone(listed), func(item string) bool { return slices.Contains(gone, item) })
		if err := cfg.Set(key, kept); err != nil {
			return "", err
		}
		return "Removed " + strings.Join(gone, ", ") + ". New sandboxes will start without them.", nil
	}
}

// Host Docker socket paths that grant daemon control.
var sockets = []string{"/var/run/docker.sock", "/run/docker.sock", "//./pipe/docker_engine", `\\.\pipe\docker_engine`}

// hostOf extracts the host path portion of a Docker volume spec, preserving Windows drive prefixes.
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

// mounts flags volume mounts that expose the Docker socket, host root, home directory, or credential folders.
func mounts(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !used(cfg) {
		return nil, nil
	}
	listed := cfg.GetStringSlice(dockerconfig.Volumes)
	home, _ := os.UserHomeDir()
	var homes []string
	if home != "" {
		homes = []string{home}
	}
	// A volume inside a credential location, or one holding a credential location, exposes credentials to the sandbox.
	places := cfg.Secrets().Places(homes, []string{cfg.Dir()})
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
			slices.ContainsFunc(places, func(place string) bool { return fsx.Within(path, place) || fsx.Within(place, path) }):
			keys = append(keys, volume)
		}
	}
	var out []security.Finding
	if len(socket) > 0 {
		out = append(out, security.Finding{Key: "socket", Severity: security.Critical, Title: "Sandbox mounts the Docker socket",
			About: "Mounting the Docker socket lets commands inside the sandbox launch new containers with host-level access, bypassing " +
				"isolation.",
			Fix:     "Remove " + strings.Join(socket, ", ") + " from Volumes in Docker sandbox settings.",
			Repairs: "Removes " + strings.Join(socket, ", ") + " from Volumes.", Repair: without(cfg, dockerconfig.Volumes, listed, socket)})
	}
	if len(wide) > 0 {
		out = append(out, security.Finding{Key: "wide", Severity: security.High, Title: "The sandbox has access to the host filesystem or your home folder",
			About:   "Volumes mounts " + strings.Join(wide, ", ") + ", allowing sandbox commands to read and change host files and credentials.",
			Fix:     "Limit Volumes in Docker sandbox settings to the folders needed for the task.",
			Repairs: "Removes " + strings.Join(wide, ", ") + " from Volumes.", Repair: without(cfg, dockerconfig.Volumes, listed, wide)})
	}
	if len(keys) > 0 {
		out = append(out, security.Finding{Key: "keys", Severity: security.High, Title: "The sandbox has access to credential folders",
			About:   "Volumes mounts " + strings.Join(keys, ", ") + ", exposing SSH, cloud or icebath credentials to sandbox commands.",
			Fix:     "Remove these folders from Volumes in Docker sandbox settings. Use a dedicated key for the sandbox.",
			Repairs: "Removes " + strings.Join(keys, ", ") + " from Volumes.", Repair: without(cfg, dockerconfig.Volumes, listed, keys)})
	}
	return out, nil
}

// Dangerous docker run flags that weaken or bypass container isolation, compiled on first use.
var escaping = lazyRegexp(`(?i)^(?:--privileged(?:=true)?|--(?:pid|net|network|ipc|uts|userns|cgroupns)=host|` +
	`--cap-add=(?:all|sys_admin|sys_module|sys_ptrace|sys_rawio|dac_read_search|net_admin)|--device=.*|` +
	`--security-opt=(?:seccomp[=:]unconfined|apparmor[=:]unconfined|label[=:]disable|no-new-privileges[=:]false))$`)

// Flags that accept their value as the following argument.
var valued = []string{"--pid", "--net", "--network", "--ipc", "--uts", "--userns", "--cgroupns", "--cap-add", "--device", "--security-opt"}

// flags detects docker run flags in ExtraArgs that grant host privileges, host namespaces, or disable confinement.
func flags(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !used(cfg) {
		return nil, nil
	}
	listed := cfg.GetStringSlice(dockerconfig.ExtraArgs)
	var gone []string
	kept := []string{}
	dangerous := escaping()
	for i := 0; i < len(listed); i++ {
		flag := strings.TrimSpace(listed[i])
		if slices.Contains(valued, strings.ToLower(flag)) && i+1 < len(listed) {
			if dangerous.MatchString(flag + "=" + strings.TrimSpace(listed[i+1])) {
				gone = append(gone, listed[i], listed[i+1])
			} else {
				kept = append(kept, listed[i], listed[i+1])
			}
			i++
			continue
		}
		if dangerous.MatchString(flag) {
			gone = append(gone, listed[i])
			continue
		}
		kept = append(kept, listed[i])
	}
	if len(gone) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Critical, Title: "Sandbox flags disable container isolation",
		About:   "Docker Flags include " + strings.Join(gone, " ") + ", granting host-level privileges or disabling confinement.",
		Fix:     "Remove those flags from Flags in Docker sandbox settings.",
		Repairs: "Removes " + strings.Join(gone, " ") + " from Flags.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(dockerconfig.ExtraArgs, kept); err != nil {
				return "", err
			}
			return "Removed " + strings.Join(gone, " ") + " from Flags. New sandboxes will start without them.", nil
		}}}, nil
}

// Pattern matching environment variable names likely to contain secrets, compiled on first use.
var secretName = lazyRegexp(`(?i)(?:^|_)(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PASS|PWD|CREDENTIALS?|AUTH|SESSION|COOKIE)(?:_|$)`)

// forward detects secret-like environment variables passed into the sandbox via ForwardEnv.
func forward(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !used(cfg) {
		return nil, nil
	}
	listed := cfg.GetStringSlice(dockerconfig.ForwardEnv)
	var keys []string
	secrets := secretName()
	for _, name := range listed {
		if name = strings.TrimSpace(name); config.Credential(name) || secrets.MatchString(name) {
			keys = append(keys, name)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Sandbox receives forwarded secrets: " + strings.Join(keys, ", "),
		About:   "Forwarded passes " + strings.Join(keys, ", ") + " into the Docker sandbox, exposing those secrets to any command run inside it.",
		Fix:     "Remove them from Forwarded and set dedicated sandbox values in Variables.",
		Repairs: "Removes " + strings.Join(keys, ", ") + " from Forwarded.", Repair: without(cfg, dockerconfig.ForwardEnv, listed, keys)}}, nil
}
