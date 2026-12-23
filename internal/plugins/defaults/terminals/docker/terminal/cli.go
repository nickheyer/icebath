package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// engine identifies a Docker or Podman executable and its profile-scoped environment.
type engine struct {
	program string
	env     map[string]string
	// Executable path formatted using the unexpanded config value.
	shown string
}

// engine resolves the Docker or Podman binary and environment for cfg.
func (r *registrant) engine(cfg *config.Config) engine {
	env := r.host.ChildEnv(cfg, nil)
	program := sandbox.Docker(cfg, env)
	return engine{program: program, env: env, shown: sandbox.Told(cfg, program)}
}

// Environment variables that distinguish daemon connections and client configurations.
var daemonVariables = []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "CONTAINER_HOST",
	"CONTAINER_CONNECTION", "HOME"}

// daemon returns a unique cache key for the daemon targeted by this engine.
func (e engine) daemon() string {
	key := e.program
	for _, name := range daemonVariables {
		key += "\x00" + e.env[name]
	}
	return key
}

// environ merges values into the engine environment for child processes.
func (e engine) environ(values map[string]string) []string {
	if len(values) == 0 {
		return proc.Environ(e.env)
	}
	env := maps.Clone(e.env)
	maps.Copy(env, values)
	return proc.Environ(env)
}

// capture runs the engine with args and returns captured output.
func (e engine) capture(ctx context.Context, timeout time.Duration, args ...string) (*terminal.Captured, error) {
	return terminal.Capture(ctx, append([]string{e.program}, args...), timeout, e.environ(nil))
}

// runtimeName returns "Podman" or "Docker" based on the executable.
func runtimeName(program string) string {
	if sandbox.Podman(program) {
		return "Podman"
	}
	return "Docker"
}

// startHint returns instructions to start the container runtime.
func startHint(program string) string {
	if runtimeName(program) == "Podman" {
		return "Run `podman machine start`, then try again."
	}
	return "Start Docker, then try again."
}

// query runs the engine command and logs debug messages on execution or non-zero exit failures.
func (e engine) query(ctx context.Context, timeout time.Duration, fail, nonzero string, args ...string) *terminal.Captured {
	captured, err := e.capture(ctx, timeout, args...)
	if err != nil {
		log.Debug().Err(err).Msg(fail)
		return nil
	}
	if nonzero != "" && captured.Code != 0 {
		log.Debug().Int("code", captured.Code).Str("stderr", strings.TrimSpace(captured.Stderr)).Msg(nonzero)
		return nil
	}
	return captured
}

// Pattern matching characters disallowed in Docker label values, compiled on first use.
var labelBad = lazyRegexp(`[^A-Za-z0-9_.-]`)

// label sanitizes value to a valid 63-character Docker label.
func label(value string) string {
	out := labelBad().ReplaceAllString(value, "_")
	if len(out) > 63 {
		out = out[:63]
	}
	if out == "" {
		return "unknown"
	}
	return out
}

// identity returns the profile label used for container reuse and orphan cleanup.
func identity(cfg *config.Config, shared string) string {
	if shared == "" {
		return label(cfg.Profile())
	}
	digest := sha256.Sum256([]byte(shared))
	name := label(shared)
	if len(name) > 50 {
		name = name[:50]
	}
	return name + "-" + hex.EncodeToString(digest[:])[:12]
}

// short truncates a container ID to 12 characters for logging.
func short(id string) string {
	return id[:min(12, len(id))]
}
