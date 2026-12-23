// Package sandbox manages the default container image built from the embedded Dockerfile and the internal network that keeps
// proxy-only sandboxes behind the key proxy.
package sandbox

import (
	"bufio"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

//go:embed Dockerfile
var Dockerfile string

// Image is the local tag for the default sandbox container image.
const Image = "localhost/icebath-sandbox:desktop"

// DigestLabel records the Dockerfile SHA-256 digest on built images.
const DigestLabel = "app.icebath.sandbox.dockerfile"

// Repository hosts published multi-arch sandbox images tagged by Dockerfile digest.
const Repository = "ghcr.io/lotekrelay/icebath-sandbox"

// Maximum duration for building the sandbox image.
const buildTimeout = 45 * time.Minute

// Maximum duration for pulling the published image before falling back to a local build.
const pullTimeout = 20 * time.Minute

// Published returns the published image reference matching the embedded Dockerfile.
func Published() string {
	return Repository + ":" + Digest()
}

// Default reports whether image is the default local sandbox image.
func Default(image string) bool {
	return strings.TrimSpace(image) == Image
}

// Fallback locations checked for docker outside PATH.
var dockerPaths = []string{"/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/Applications/Docker.app/Contents/Resources/bin/docker"}

// Docker returns the container CLI path from config, env PATH (docker then podman), or fallback paths, or "" if none is found.
func Docker(cfg *config.Config, env map[string]string) string {
	if program := cfg.GetPath(terminalconfig.ContainerProgram); program != "" {
		if fsx.Executable(program) {
			log.Debug().Str("path", Told(cfg, program)).Msg("Using configured container engine")
			return program
		}
	}
	var path string
	for name, value := range env {
		if name == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(name, "PATH") {
			path = value
		}
	}
	if found := packages.Which("docker", path); found != "" {
		return found
	}
	if found := packages.Which("podman", path); found != "" {
		log.Debug().Str("path", found).Msg("Using podman as container runtime")
		return found
	}
	for _, path := range dockerPaths {
		if fsx.Executable(path) {
			log.Debug().Str("path", path).Msg("Found docker at non-PATH location")
			return path
		}
	}
	return ""
}

// Told returns the raw written container program setting (preserving ${NAME}) if it matches program, or program itself.
func Told(cfg *config.Config, program string) string {
	written := strings.TrimSpace(cast.ToString(cfg.Written(terminalconfig.ContainerProgram)))
	if written != "" && program != "" && program == cfg.GetPath(terminalconfig.ContainerProgram) {
		return written
	}
	return program
}

// Podman reports whether program is a podman executable.
func Podman(program string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(program)), "podman")
}

// Digest returns the SHA-256 hex digest of the embedded Dockerfile.
func Digest() string {
	sum := sha256.Sum256([]byte(Dockerfile))
	return hex.EncodeToString(sum[:])
}

// Instruction represents a parsed Dockerfile directive with continuation lines joined.
type Instruction struct {
	Keyword string
	Args    string
}

// Instructions parses the embedded Dockerfile into ordered instructions, starting with FROM.
func Instructions() ([]Instruction, error) {
	var out []Instruction
	var pending strings.Builder
	for _, raw := range strings.Split(Dockerfile, "\n") {
		line := strings.TrimSpace(raw)
		if pending.Len() == 0 && (line == "" || strings.HasPrefix(line, "#")) {
			continue
		}
		if continued, ok := strings.CutSuffix(line, "\\"); ok {
			pending.WriteString(continued + " ")
			continue
		}
		pending.WriteString(line)
		keyword, args, _ := strings.Cut(pending.String(), " ")
		out = append(out, Instruction{Keyword: strings.ToUpper(keyword), Args: strings.TrimSpace(args)})
		pending.Reset()
	}
	if pending.Len() > 0 {
		return nil, errors.New("Embedded sandbox Dockerfile ends mid-continuation.")
	}
	if len(out) == 0 || out[0].Keyword != "FROM" {
		return nil, errors.New("Embedded sandbox Dockerfile does not start with FROM.")
	}
	return out, nil
}

// Recipe returns the base image and remaining Dockerfile instructions as commands.
func Recipe() (string, []string, error) {
	steps, err := Instructions()
	if err != nil {
		return "", nil, err
	}
	commands := make([]string, 0, len(steps)-1)
	for _, step := range steps[1:] {
		commands = append(commands, step.Keyword+" "+step.Args)
	}
	return steps[0].Args, commands, nil
}

// Apptainer converts the embedded Dockerfile into an Apptainer definition file.
func Apptainer() (string, error) {
	steps, err := Instructions()
	if err != nil {
		return "", err
	}
	var env, post []string
	for _, step := range steps[1:] {
		switch step.Keyword {
		case "ENV":
			for _, pair := range strings.Fields(step.Args) {
				env = append(env, "export "+pair)
			}
			post = append(post, "export "+step.Args)
		case "RUN":
			post = append(post, "( "+step.Args+" )")
		default:
			return "", fmt.Errorf("Dockerfile instruction %s is unsupported by Apptainer, so Apptainer cannot build the sandbox image.", step.Keyword)
		}
	}
	return "Bootstrap: docker\nFrom: " + apptainerRef(steps[0].Args) + "\n\n%environment\n    " + strings.Join(env, "\n    ") +
		"\n\n%post\n    set -e\n    " + strings.Join(post, "\n    ") + "\n", nil
}

// apptainerRef drops any tag when a digest is present so Apptainer accepts the image reference.
func apptainerRef(ref string) string {
	name, digest, ok := strings.Cut(ref, "@")
	if !ok {
		return ref
	}
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	return name + "@" + digest
}

// Matches step header lines from BuildKit, Podman, and classic Docker builders.
var buildStep = lazyRegexp(`^(#\d+ \[[^\]]*\d+/\d+\] .*|STEP \d+/\d+: .*|Step \d+/\d+ : .*)$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var building sync.Mutex

// builtDigest returns the Dockerfile digest label on the local image, or "" if missing.
func builtDigest(ctx context.Context, docker string, env map[string]string, image string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, docker, "image", "inspect", image, "--format", `{{index .Config.Labels "`+DigestLabel+`"}}`)
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Ensure pulls or builds the default sandbox image using docker/podman if the local image does not match the Dockerfile digest.
func Ensure(ctx context.Context, docker string, env map[string]string, image string, progress func(line string, headline bool)) error {
	if !Default(image) {
		return nil
	}
	digest := Digest()
	if builtDigest(ctx, docker, env, image) == digest {
		return nil
	}
	building.Lock()
	defer building.Unlock()
	if builtDigest(ctx, docker, env, image) == digest {
		return nil
	}
	if progress == nil {
		progress = func(string, bool) {}
	}
	if pulled(ctx, docker, env, image, digest, progress) {
		progress(fmt.Sprintf("Sandbox image %s is ready.", image), true)
		return nil
	}
	argv := []string{"build"}
	if !Podman(docker) {
		argv = append(argv, "--progress=plain")
	}
	argv = append(argv, "--label", DigestLabel+"="+digest, "-t", image, "-")
	progress(fmt.Sprintf("Building sandbox image %s from the embedded Dockerfile.", image), true)
	bounded, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	cmd := exec.CommandContext(bounded, docker, argv...)
	cmd.Stdin = strings.NewReader(Dockerfile)
	build := maps.Clone(env)
	if build == nil {
		build = map[string]string{}
	}
	build["DOCKER_BUILDKIT"] = "1"
	cmd.Env = proc.Environ(build)
	tail, err := stream(cmd, func(line string) { progress(line, buildStep().MatchString(line)) })
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("Build of sandbox image %s was cancelled.", image)
		case bounded.Err() != nil:
			return fmt.Errorf("Build of sandbox image %s timed out after %s.", image, strs.Span(buildTimeout))
		}
		if len(tail) == 0 {
			return fmt.Errorf("Failed to start build of sandbox image %s: %w", image, err)
		}
		return fmt.Errorf("Build of sandbox image %s failed: %w\nLast output:\n%s", image, err, strings.Join(tail, "\n"))
	}
	if got := builtDigest(context.Background(), docker, env, image); got != digest {
		return fmt.Errorf("Built sandbox image %s has digest label %q instead of %s.", image, got, digest)
	}
	progress(fmt.Sprintf("Sandbox image %s is ready.", image), true)
	return nil
}

// pulled attempts to pull and tag the published sandbox image, returning true if it matches digest.
func pulled(ctx context.Context, docker string, env map[string]string, image, digest string, progress func(line string, headline bool)) bool {
	published := Published()
	progress(fmt.Sprintf("Downloading published sandbox image %s.", published), true)
	pullCtx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	cmd := exec.CommandContext(pullCtx, docker, "pull", published)
	cmd.Env = proc.Environ(env)
	if _, err := stream(cmd, func(line string) { progress(line, false) }); err != nil {
		log.Debug().Err(err).Str("image", published).Msg("Failed to download published sandbox image; building locally")
		progress("Published sandbox image unavailable; building locally.", true)
		return false
	}
	if builtDigest(ctx, docker, env, published) != digest {
		log.Warn().Str("image", published).Msg("Published sandbox image is missing Dockerfile digest label; building locally")
		return false
	}
	tagCtx, cancelTag := context.WithTimeout(ctx, 30*time.Second)
	defer cancelTag()
	tag := exec.CommandContext(tagCtx, docker, "tag", published, image)
	tag.Env = proc.Environ(env)
	proc.HideWindow(tag)
	if out, err := tag.CombinedOutput(); err != nil {
		log.Warn().Err(err).Str("output", strings.TrimSpace(string(out))).Msg("Failed to tag published sandbox image as " + image)
		return false
	}
	return builtDigest(ctx, docker, env, image) == digest
}

// stream runs cmd and streams combined stdout/stderr lines to see, returning the last 20 lines and wait error.
func stream(cmd *exec.Cmd, see func(line string)) ([]string, error) {
	proc.HideWindow(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var tail []string
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if tail = append(tail, line); len(tail) > 20 {
			tail = tail[1:]
		}
		see(line)
	}
	return tail, cmd.Wait()
}
