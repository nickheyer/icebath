package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

const (
	pidsLimit = "2048"
	// Maximum fallback /host-cwd-N mount targets when /workspace is occupied.
	hostCwdMounts = 3
)

// Base capability and tmpfs flags applied to every container.
var baseSecurity = []string{"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--cap-add", "CHOWN", "--cap-add", "FOWNER",
	"--tmpfs", "/tmp:rw,nosuid,size=512m", "--tmpfs", "/var/tmp:rw,noexec,nosuid,size=256m"}

// securityArgs returns capability, tmpfs, and no-new-privileges flags for a container.
func securityArgs(asHostUser, runExec, snap bool) []string {
	args := append([]string{}, baseSecurity...)
	if !snap {
		args = append(args, "--security-opt", "no-new-privileges")
	}
	if runExec {
		args = append(args, "--tmpfs", "/run:rw,exec,nosuid,size=64m")
	} else {
		args = append(args, "--tmpfs", "/run:rw,noexec,nosuid,size=64m")
	}
	if !asHostUser {
		args = append(args, "--cap-add", "SETUID", "--cap-add", "SETGID")
	}
	return args
}

// hostUserArgs returns --user uid:gid when running as the host user on POSIX systems.
func hostUserArgs(asHostUser bool) []string {
	if !asHostUser {
		return nil
	}
	if runtime.GOOS == "windows" {
		log.Warn().Msg(dockerconfig.RunAsHostUser + " is enabled, but this OS does not expose POSIX UID/GID; using the image's default user.")
		return nil
	}
	spec := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	log.Info().Str("user", spec).Msg("Docker: running container as host user")
	return []string{"--user", spec}
}

// setsShm reports whether extra flags already specify --shm-size.
func setsShm(extra []string) bool {
	for _, arg := range extra {
		if arg == "--shm-size" || strings.HasPrefix(arg, "--shm-size=") {
			return true
		}
	}
	return false
}

// networkMode returns the --network or --net value from extra flags.
func networkMode(extra []string) (string, bool) {
	for i, arg := range extra {
		for _, flag := range []string{"--network", "--net"} {
			if arg == flag {
				if i+1 < len(extra) {
					return extra[i+1], true
				}
				return "", true
			}
			if value, ok := strings.CutPrefix(arg, flag+"="); ok {
				return value, true
			}
		}
	}
	return "", false
}

// probe caches a tri-state daemon capability check result.
type probe struct {
	known, ok bool
}

// resourceArgs builds docker run flags for CPU, memory, PID, shared memory, disk quota, and network isolation.
func (r *registrant) resourceArgs(ctx context.Context, docker engine, o *options) ([]string, error) {
	var args []string
	if r.cgroupLimits(ctx, docker, o.image) {
		if o.cpu > 0 {
			args = append(args, "--cpus", strconv.FormatFloat(o.cpu, 'f', -1, 64))
		}
		if o.memory > 0 {
			args = append(args, "--memory", fmt.Sprintf("%dm", o.memory))
		}
		args = append(args, "--pids-limit", pidsLimit)
	}
	if o.shm != "" && !setsShm(o.extra) {
		args = append(args, "--shm-size", o.shm)
	}
	if o.disk > 0 && runtime.GOOS != "darwin" {
		if r.storageOpt(ctx, docker) {
			args = append(args, "--storage-opt", fmt.Sprintf("size=%dm", o.disk))
		} else {
			log.Warn().Msg("Docker storage driver does not support per-container disk limits (requires overlay2 on XFS with pquota). " +
				"Container will run without disk quota.")
		}
	}
	switch o.networkKind() {
	case networkNone:
		switch mode, set := networkMode(o.extra); {
		case !set:
			args = append(args, "--network=none")
		case mode != "none":
			// Report the flag using the raw unexpanded setting value.
			told, _ := networkMode(o.said.All(o.extra))
			return nil, fmt.Errorf("Network is disabled in the Docker settings of /sandbox, but Flags specifies --network=%s. Remove "+
				"that flag or enable Network.", strconv.Quote(told))
		}
	case networkProxyOnly:
		if _, set := networkMode(o.extra); set {
			told, _ := networkMode(o.said.All(o.extra))
			return nil, fmt.Errorf("The key proxy requires the %s network, but Flags specifies --network=%s. Remove that flag or turn off "+
				"proxy.enforce_on_docker in /settings.", egressNetwork, strconv.Quote(told))
		}
		args = append(args, "--network", egressNetwork)
	case networkOn:
	}
	return args, nil
}

// cgroupLimits probes whether the daemon supports CPU, memory, and PID limit flags.
func (r *registrant) cgroupLimits(ctx context.Context, docker engine, image string) bool {
	daemon := docker.daemon()
	r.mu.Lock()
	known := r.cgroups[daemon]
	r.mu.Unlock()
	if known.known {
		return known.ok
	}
	if docker.program == "" || image == "" {
		return false
	}
	captured, err := docker.capture(ctx, 60*time.Second, "run", "--rm", "--cpus", "0.5", "--memory", "64m", "--pids-limit", "32", image, "sleep", "0")
	if err != nil {
		log.Warn().Err(err).Msg("Cgroup limit probe failed; containers will run without CPU, memory, or PID limits until a probe succeeds")
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if captured.Code == 0 {
		r.cgroups[daemon] = probe{known: true, ok: true}
		return true
	}
	stderr := strings.TrimSpace(captured.Stderr)
	if !strings.Contains(strings.ToLower(stderr), "cgroup") {
		log.Warn().Int("code", captured.Code).Str("stderr", strs.Head(stderr, 500)).
			Msg("Cgroup limit probe could not determine support. Containers run without CPU/memory/PID limits until a probe succeeds.")
		return false
	}
	r.cgroups[daemon] = probe{known: true}
	log.Warn().Str("stderr", strs.Head(stderr, 500)).Msg("Cgroup resource limits (--cpus/--memory/--pids-limit) not available in this " +
		"environment. Containers will run without CPU, memory or PID limits. To enable, delegate the cpu, memory and pids cgroup " +
		"controllers to this container.")
	return false
}

// storageOpt probes whether the daemon supports per-container --storage-opt size quotas.
func (r *registrant) storageOpt(ctx context.Context, docker engine) bool {
	daemon := docker.daemon()
	r.mu.Lock()
	known := r.storage[daemon]
	r.mu.Unlock()
	if known.known {
		return known.ok
	}
	captured, err := docker.capture(ctx, 10*time.Second, "info", "--format", "{{.Driver}}")
	if err != nil || captured.Code != 0 {
		return false
	}
	if strings.ToLower(strings.TrimSpace(captured.Stdout)) != "overlay2" {
		r.mu.Lock()
		r.storage[daemon] = probe{known: true}
		r.mu.Unlock()
		return false
	}
	created, err := docker.capture(ctx, 15*time.Second, "create", "--storage-opt", "size=1m", "hello-world")
	if err != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if created.Code == 0 {
		r.storage[daemon] = probe{known: true, ok: true}
		if id := strings.TrimSpace(created.Stdout); id != "" {
			docker.capture(ctx, 5*time.Second, "rm", id)
		}
	} else if strings.Contains(strings.ToLower(created.Stderr), "storage") {
		r.storage[daemon] = probe{known: true}
	}
	log.Debug().Bool("supported", r.storage[daemon].ok).Msg("Docker --storage-opt support")
	return r.storage[daemon].ok
}

// s6Init reports whether an entrypoint is one used by s6-overlay init systems.
func s6Init(entrypoint string) bool {
	return entrypoint == "/init" || entrypoint == "/package/admin/s6-overlay/command/init"
}

// initEntrypoint reports whether the image entrypoint uses s6-overlay init.
func initEntrypoint(ctx context.Context, docker engine, image string) bool {
	captured := docker.query(ctx, 15*time.Second, "Docker: could not inspect entrypoint", "Docker: image inspect returned nonzero", "image",
		"inspect", image, "--format", "{{json .Config.Entrypoint}}")
	if captured == nil {
		return false
	}
	raw := strings.TrimSpace(captured.Stdout)
	if raw == "" || raw == "null" {
		return false
	}
	var entrypoint any
	if err := json.Unmarshal([]byte(raw), &entrypoint); err != nil {
		return false
	}
	switch v := entrypoint.(type) {
	case string:
		return s6Init(strings.TrimSpace(v))
	case []any:
		if len(v) > 0 {
			first, _ := v[0].(string)
			return s6Init(strings.TrimSpace(first))
		}
	}
	return false
}

// Matches a host:container[:opts] volume specification, compiled on first use.
var volumeSpec = lazyRegexp(`^(.+):(/[^:]+)(?::[^:]*)?$`)

func splitVolume(spec string) (string, string, bool) {
	m := volumeSpec().FindStringSubmatch(strings.TrimSpace(spec))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// volumeArgs formats valid volume specs as -v flags and logs unexpanded invalid entries.
func volumeArgs(volumes []string, words terminal.Said) []string {
	var args []string
	for _, volume := range volumes {
		told := strings.TrimSpace(words.Say(volume))
		if volume = strings.TrimSpace(volume); volume == "" {
			continue
		}
		if !strings.Contains(volume, ":") {
			log.Warn().Str("volume", told).Msg("Docker volume missing colon, skipping")
			continue
		}
		args = append(args, "-v", volume)
	}
	return args
}

// mountTaken reports whether args already mount a volume at target.
func mountTaken(args []string, target string) bool {
	target = cmpRoot(strings.TrimRight(target, "/"))
	for _, arg := range args {
		if _, container, ok := splitVolume(arg); ok && cmpRoot(strings.TrimRight(container, "/")) == target {
			return true
		}
	}
	return false
}

func cmpRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// existingMount returns the container path already bound to host, if any.
func existingMount(args []string, host string) string {
	want := terminal.HostKey(host)
	if want == "" {
		return ""
	}
	for _, arg := range args {
		if h, container, ok := splitVolume(arg); ok && terminal.HostKey(h) == want {
			return container
		}
	}
	return ""
}

// workspaceTaken reports whether args already mount /workspace.
func workspaceTaken(args []string) bool {
	for _, arg := range args {
		if strings.Contains(arg, ":/workspace") {
			return true
		}
	}
	return false
}

// bindTarget chooses the container mount point for host and reports whether it was already mounted.
func bindTarget(args []string, host string) (target string, existing bool) {
	if mount := existingMount(args, host); mount != "" {
		return mount, true
	}
	if !workspaceTaken(args) {
		return "/workspace", false
	}
	for i := range hostCwdMounts {
		candidate := "/host-cwd"
		if i > 0 {
			candidate = fmt.Sprintf("/host-cwd-%d", i+1)
		}
		if !mountTaken(args, candidate) {
			return candidate, false
		}
	}
	return fmt.Sprintf("/host-cwd-%d", hostCwdMounts), false
}

// Matches a Windows drive-letter path, compiled on first use.
var windowsDrive = lazyRegexp(`^[A-Za-z]:[\\/]`)

// absHost resolves an absolute host path, leaving Windows paths intact on non-Windows hosts.
func absHost(dir string) string {
	expanded := fsx.ExpandHome(dir)
	if windowsDrive().MatchString(expanded) && runtime.GOOS != "windows" {
		return expanded
	}
	if abs, err := filepath.Abs(expanded); err == nil {
		return abs
	}
	return expanded
}

// mount determines the host path and container mount point for the session working directory.
func mount(cfg *config.Config, dir string) (string, string) {
	if dir == "" {
		return "", ""
	}
	host := absHost(dir)
	if !cfg.GetBool(dockerconfig.MountCwd) && !windowsDrive().MatchString(dir) && !windowsDrive().MatchString(host) {
		return "", ""
	}
	if !fsx.IsDir(host) {
		log.Debug().Str("host_cwd", dir).Msg("Skipping docker cwd mount: host_cwd is not a valid directory")
		return "", ""
	}
	if fsx.Within(host, "/workspace") || fsx.Within(host, "/root") {
		return "", ""
	}
	words := terminal.Said{}
	volumes, err := list(cfg, dockerconfig.Volumes, words)
	if err != nil {
		log.Warn().Err(err).Msg("Docker volumes are unreadable; mounting working directory at /workspace")
	}
	target, _ := bindTarget(volumeArgs(volumes, words), host)
	return host, target
}

// exposed reports whether settings mount any host paths into the sandbox.
func exposed(cfg *config.Config) bool {
	if cfg.GetBool(dockerconfig.MountCwd) {
		return true
	}
	volumes, _ := list(cfg, dockerconfig.Volumes, nil)
	for _, volume := range volumes {
		if hostVolume(volume) {
			return true
		}
	}
	return false
}

// HostMounts returns all writable host directories mounted into the container.
func (e *environment) HostMounts() []terminal.Mount {
	var out []terminal.Mount
	if host, target := e.Mount(); host != "" && target != "" {
		out = append(out, terminal.Mount{Host: host, Sandbox: target})
	}
	if e.box == nil || e.box.spec == nil || e.box.spec.Config == nil {
		return out
	}
	volumes, _ := list(e.box.spec.Config, dockerconfig.Volumes, nil)
	specs := volumeSpec()
	for _, raw := range volumes {
		if !hostVolume(raw) {
			continue
		}
		trimmed := strings.TrimSpace(raw)
		m := specs.FindStringSubmatch(trimmed)
		if m == nil {
			continue
		}
		if idx := strings.LastIndex(trimmed, ":"); idx > len(m[1]) {
			opts := strings.Split(trimmed[idx+1:], ",")
			if slices.Contains(opts, "ro") {
				continue
			}
		}
		host := absHost(m[1])
		if host != "" && !slices.ContainsFunc(out, func(item terminal.Mount) bool { return item.Sandbox == m[2] }) {
			out = append(out, terminal.Mount{Host: host, Sandbox: m[2]})
		}
	}
	return out
}

// hostVolume reports whether a volume spec references a host path rather than a named volume.
func hostVolume(spec string) bool {
	volume := strings.TrimSpace(spec)
	for _, prefix := range []string{"/", "~", "./", "../"} {
		if strings.HasPrefix(volume, prefix) {
			return true
		}
	}
	return len(volume) >= 3 && volume[1] == ':' && (volume[2] == '/' || volume[2] == '\\')
}

// followsMount reports whether cwd should follow the mounted host directory instead of remaining a host path.
func followsMount(cwd, mount string) bool {
	if mount == "" || cwd == "" || cwd == mount {
		return false
	}
	if unusable(cwd) {
		return true
	}
	return cwd == "/workspace" && mount != "/workspace"
}

// unusable reports whether cwd is a host path (home, Windows drive, or relative) invalid inside the container.
func unusable(cwd string) bool {
	return strings.HasPrefix(cwd, "/Users/") || strings.HasPrefix(cwd, "/home/") || windowsDrive().MatchString(cwd) || !strings.HasPrefix(cwd, "/")
}

// volatile reports whether a mount source lives under the host temp directory.
func volatile(spec string) bool {
	if spec == "-v" || spec == "--mount" || !strings.Contains(spec, ":") {
		return false
	}
	source, _, ok := splitVolume(spec)
	if !ok {
		source, _, _ = strings.Cut(spec, ":")
	}
	if windowsDrive().MatchString(source) {
		return false
	}
	return fsx.Inside(fsx.ExpandHome(source), os.TempDir())
}

// fingerprint hashes immutable container properties (profile directory, image, and mounts) for reuse matching.
func fingerprint(cfg *config.Config, image string, mounts []string) string {
	home, _ := filepath.Abs(cfg.ProfileDir(cfg.Profile()))
	if runtime.GOOS == "windows" {
		home = strings.ToLower(filepath.ToSlash(home))
	}
	canonical := make([]string, 0, len(mounts))
	for _, spec := range mounts {
		if volatile(spec) {
			_, rest, _ := strings.Cut(spec, ":")
			canonical = append(canonical, "<volatile-tempdir-mount>:"+rest)
		} else {
			canonical = append(canonical, spec)
		}
	}
	payload, _ := json.Marshal(map[string]any{"icebath_home": home, "image": image, "mount_args": canonical})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])[:24]
}

// nameOnly emits -e NAME flags so variable values are passed through the process environment rather than argv.
func nameOnly(values map[string]string) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	args := make([]string, 0, 2*len(names))
	for _, name := range names {
		args = append(args, "-e", name)
	}
	return args
}
