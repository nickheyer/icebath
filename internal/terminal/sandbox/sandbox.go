// Image icebath builds for its container sandboxes, which every container backend starts from unless told otherwise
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

//go:embed Dockerfile
var Dockerfile string

// Name of the image built from the Dockerfile
const Image = "localhost/icebath-sandbox:desktop"

// Image label holding the digest of the Dockerfile a build came from
const DigestLabel = "app.icebath.sandbox.dockerfile"

// Repository the release publishes the image built from the Dockerfile to, for amd64 and arm64, tagged by the Dockerfile's digest
const Repository = "ghcr.io/nickheyer/icebath-sandbox"

// Longest a build may take
const buildTimeout = 45 * time.Minute

// Longest the download of the published image may take before it is built here instead
const pullTimeout = 20 * time.Minute

// The image the release published from this Dockerfile, which carries the same label a build here gives it
func Published() string {
	return Repository + ":" + Digest()
}

// Whether the image is the one icebath builds
func Default(image string) bool {
	return strings.TrimSpace(image) == Image
}

// Places docker is installed outside PATH
var dockerPaths = []string{"/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/Applications/Docker.app/Contents/Resources/bin/docker"}

// Docker or podman program of the profile: the one the container program setting names when it can run, else docker, then podman, on
// the PATH of env, the environment the profile's docker client runs with, else docker in the usual install places; empty when there is
// none
func Docker(cfg *config.Config, env map[string]string) string {
	if program := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(terminalconfig.ContainerProgram))); program != "" {
		if fsx.Executable(program) {
			log.Debug().Str("path", Told(cfg, program)).Msg("Using the container program setting")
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

// The docker or podman program as a person is told it: the container program setting as it writes it, every ${NAME} kept, when the
// program is the one it names, else the program as it was found
func Told(cfg *config.Config, program string) string {
	written := strings.TrimSpace(cast.ToString(cfg.Written(terminalconfig.ContainerProgram)))
	if written != "" && program != "" && program == fsx.ExpandHome(strings.TrimSpace(cfg.GetString(terminalconfig.ContainerProgram))) {
		return written
	}
	return program
}

// Whether the program is podman rather than docker
func Podman(program string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(program)), "podman")
}

// Hex sha256 of the Dockerfile
func Digest() string {
	sum := sha256.Sum256([]byte(Dockerfile))
	return hex.EncodeToString(sum[:])
}

// Keyword and arguments of one Dockerfile instruction, continuation lines joined
type Instruction struct {
	Keyword string
	Args    string
}

// Instructions of the Dockerfile in order, its comments and blank lines dropped; the first is FROM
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
		return nil, errors.New("The sandbox Dockerfile that comes with icebath ends in the middle of a continued line.")
	}
	if len(out) == 0 || out[0].Keyword != "FROM" {
		return nil, errors.New("The sandbox Dockerfile that comes with icebath does not start with FROM.")
	}
	return out, nil
}

// Base image and the rest of the Dockerfile as commands, for backends that build from a registry image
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

// Apptainer definition doing what the Dockerfile does, its ENV exported at build and at run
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
			return "", fmt.Errorf("The sandbox Dockerfile instruction %s has no Apptainer form, so Apptainer cannot build the sandbox image.", step.Keyword)
		}
	}
	return "Bootstrap: docker\nFrom: " + apptainerRef(steps[0].Args) + "\n\n%environment\n    " + strings.Join(env, "\n    ") +
		"\n\n%post\n    set -e\n    " + strings.Join(post, "\n    ") + "\n", nil
}

// Base image reference Apptainer takes, the tag dropped where a digest pins the image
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

// Build step headers of BuildKit's plain progress, Podman's and the classic builder's
var buildStep = regexp.MustCompile(`^(#\d+ \[[^\]]*\d+/\d+\] .*|STEP \d+/\d+: .*|Step \d+/\d+ : .*)$`)

var building sync.Mutex

// Digest of the Dockerfile the local image was built from, empty when it is absent or unlabelled; env is the docker client's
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

// Readies the default image with the docker or podman CLI unless the local one matches the Dockerfile already, other images left alone: the
// image the release published from the same Dockerfile, downloaded and named as the local one, else built here from the Dockerfile.
// progress gets each line of output, headline set for the steps. env is the environment the docker client runs with, that of the profile
// the sandbox is for, which says where its daemon is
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
		progress(fmt.Sprintf("The sandbox image %s is ready.", image), true)
		return nil
	}
	argv := []string{"build"}
	if !Podman(docker) {
		argv = append(argv, "--progress=plain")
	}
	argv = append(argv, "--label", DigestLabel+"="+digest, "-t", image, "-")
	progress(fmt.Sprintf("Building the sandbox image %s from the Dockerfile that comes with icebath.", image), true)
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
	tail, err := stream(cmd, func(line string) { progress(line, buildStep.MatchString(line)) })
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("The build of the sandbox image %s was stopped before it finished.", image)
		case bounded.Err() != nil:
			return fmt.Errorf("The build of the sandbox image %s took longer than %s and was stopped.", image, strs.Span(buildTimeout))
		}
		if len(tail) == 0 {
			return fmt.Errorf("The build of the sandbox image %s could not start: %w", image, err)
		}
		return fmt.Errorf("The build of the sandbox image %s failed: %w. Its last lines:\n%s", image, err, strings.Join(tail, "\n"))
	}
	if got := builtDigest(context.Background(), docker, env, image); got != digest {
		return fmt.Errorf("The build of the sandbox image %s finished, but the image it left is labelled %q instead of %s.", image, got, digest)
	}
	progress(fmt.Sprintf("The sandbox image %s is ready.", image), true)
	return nil
}

// Downloads the image the release published from this Dockerfile and names it as the local image; whether the local image is now that one.
// A download that fails, takes too long or brings an image of another Dockerfile leaves the build to do it
func pulled(ctx context.Context, docker string, env map[string]string, image, digest string, progress func(line string, headline bool)) bool {
	published := Published()
	progress(fmt.Sprintf("Downloading the sandbox image %s, which the release built from the same Dockerfile.", published), true)
	pullCtx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	cmd := exec.CommandContext(pullCtx, docker, "pull", published)
	cmd.Env = proc.Environ(env)
	if _, err := stream(cmd, func(line string) { progress(line, false) }); err != nil {
		log.Debug().Err(err).Str("image", published).Msg("The published sandbox image could not be downloaded; building it here")
		progress("The published sandbox image could not be downloaded, so it is built here.", true)
		return false
	}
	if builtDigest(ctx, docker, env, published) != digest {
		log.Warn().Str("image", published).Msg("The published sandbox image is not labelled with the digest of its Dockerfile; building it here")
		return false
	}
	tagCtx, cancelTag := context.WithTimeout(ctx, 30*time.Second)
	defer cancelTag()
	tag := exec.CommandContext(tagCtx, docker, "tag", published, image)
	tag.Env = proc.Environ(env)
	proc.HideWindow(tag)
	if out, err := tag.CombinedOutput(); err != nil {
		log.Warn().Err(err).Str("output", strings.TrimSpace(string(out))).Msg("The published sandbox image could not be named " + image)
		return false
	}
	return builtDigest(ctx, docker, env, image) == digest
}

// Runs the command with its output and errors read line by line as they come, each handed to see; the last lines it wrote, and how it ended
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
