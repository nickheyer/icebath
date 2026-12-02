package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Container runtime the sandboxes of a profile run on: its docker or podman program and the environment the program runs in, the
// profile's own, whose variables name the daemon, the context and the client settings it reaches
type engine struct {
	program string
	env     map[string]string
	// The program as a person is told it: as the setting that names it writes it, every ${NAME} kept
	shown string
}

// Runtime of the profile, its program found on the search path of the profile's environment, empty when there is none
func (r *registrant) engine(cfg *config.Config) engine {
	env := r.host.ChildEnv(cfg, nil)
	program := sandbox.Docker(cfg, env)
	return engine{program: program, env: env, shown: sandbox.Told(cfg, program)}
}

// Variables that pick the daemon a runtime reaches and the settings of its client, which tell the runtimes of two profiles apart
var daemonVariables = []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "CONTAINER_HOST",
	"CONTAINER_CONNECTION", "HOME"}

// Key of the daemon the runtime reaches, what is learned of it is kept under
func (e engine) daemon() string {
	key := e.program
	for _, name := range daemonVariables {
		key += "\x00" + e.env[name]
	}
	return key
}

// Environment of the program carrying the values, which travel through it rather than its command line
func (e engine) environ(values map[string]string) []string {
	if len(values) == 0 {
		return proc.Environ(e.env)
	}
	env := maps.Clone(e.env)
	maps.Copy(env, values)
	return proc.Environ(env)
}

// Runs the program with the arguments to its end, its output captured
func (e engine) capture(ctx context.Context, timeout time.Duration, args ...string) (*terminal.Captured, error) {
	return terminal.Capture(ctx, append([]string{e.program}, args...), timeout, e.environ(nil))
}

// Name of the runtime a program is, as the user knows it
func runtimeName(program string) string {
	if sandbox.Podman(program) {
		return "Podman"
	}
	return "Docker"
}

// How to bring the runtime back up
func startHint(program string) string {
	if runtimeName(program) == "Podman" {
		return "Run `podman machine start`, then try again."
	}
	return "Start Docker, then try again."
}

// Output of a query of the runtime, nil with a debug line when it could not run, or exited non-zero when nonzero names that failure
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

// Characters a docker label value can't hold
var labelBad = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// A value made safe for a docker label, at most 63 characters
func label(value string) string {
	out := labelBad.ReplaceAllString(value, "_")
	if len(out) > 63 {
		out = out[:63]
	}
	if out == "" {
		return "unknown"
	}
	return out
}

// Profile label of the profile's containers, which reuse and the orphan sweep look for: the profile's name, or for a shared name that
// name with a digest of it, the same for every profile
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

// First twelve characters of a container id, as logs name it
func short(id string) string {
	return id[:min(12, len(id))]
}
