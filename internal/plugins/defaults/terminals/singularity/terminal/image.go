package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	singularityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Longest a build of another image may take before apptainer is left to pull it at each start
	pullBuild = 10 * time.Minute
	// Longest a build of icebath's own sandbox image may take
	sandboxBuild = 45 * time.Minute
)

// Image the setting names, else icebath's own sandbox image as a docker URL
func configured(cfg *config.Config) string {
	if image := strings.TrimSpace(cfg.GetString(singularityconfig.Image)); image != "" {
		return image
	}
	return "docker://" + sandbox.Image
}

// Image instances start from as the settings give it, a bare reference made a docker URL as reference makes it: as it is used, and as a
// person is told it, the setting as it writes it, every ${NAME} kept
func images(cfg *config.Config) (used, shown string) {
	given := configured(cfg)
	used, shown = reference(given), cmp.Or(terminal.Written(cfg, singularityconfig.Image), given)
	if used != given {
		shown = "docker://" + shown
	}
	return used, shown
}

// A bare registry reference as a docker URL; a URL of any scheme, a .sif file and a path that exists kept as given
func reference(image string) string {
	if strings.Contains(image, "://") || strings.HasSuffix(image, ".sif") {
		return image
	}
	if fsx.Exists(image) {
		return image
	}
	return "docker://" + image
}

// The .sif a docker URL other than icebath's own sandbox image is built into in the cache
func builtFrom(cache, image string) string {
	return filepath.Join(cache, strings.NewReplacer("/", "-", ":", "-").Replace(strings.TrimPrefix(image, "docker://"))+".sif")
}

// Images icebath built into a cache the settings name, which may hold others of the person's: those of its own sandbox image, and the one
// of the image the settings give
func builtIn(cfg *config.Config, cache string) []string {
	found, _ := filepath.Glob(filepath.Join(cache, "icebath-sandbox-*.sif"))
	image := reference(configured(cfg))
	if !strings.HasPrefix(image, "docker://") || sandbox.Default(strings.TrimPrefix(image, "docker://")) {
		return found
	}
	if target := builtFrom(cache, image); fsx.IsFile(target) {
		found = append(found, target)
	}
	return found
}

// Environment of a build, the profile's with its temp files and cache in the image cache, for apptainer and singularity alike
func (a apptainer) build(temp, cache string) []string {
	env := maps.Clone(a.env)
	for _, prefix := range []string{"APPTAINER_", "SINGULARITY_"} {
		env[prefix+"TMPDIR"], env[prefix+"CACHEDIR"] = temp, cache
	}
	return proc.Environ(env)
}

// Image an instance starts from: a .sif file as it is, icebath's own image built once from its Dockerfile, another docker URL built
// once into the cache, or that URL itself when its build fails, which apptainer then pulls at each start; any other source as it is.
// Shown is the image as the settings write it, what the log and the lines say of it
func (r *registrant) sif(ctx context.Context, cfg *config.Config, image, shown string, app apptainer, say func(string)) (string, error) {
	if strings.HasSuffix(image, ".sif") && fsx.Exists(image) {
		return image, nil
	}
	if !strings.HasPrefix(image, "docker://") {
		return image, nil
	}
	if sandbox.Default(strings.TrimPrefix(image, "docker://")) {
		return r.sandboxSIF(ctx, cfg, app, say)
	}
	cache, err := cacheDir(cfg)
	if err != nil {
		return "", err
	}
	target := builtFrom(cache, image)
	if fsx.Exists(target) {
		return target, nil
	}
	r.building.Lock()
	defer r.building.Unlock()
	if fsx.Exists(target) {
		return target, nil
	}
	log.Info().Str("source", shown).Str("target", target).Msg("Building SIF image (one-time setup)")
	for _, line := range []string{"Building the SIF image once, which takes a while…", "  From: " + shown, "  Into: " + target} {
		say(line)
	}
	temp := filepath.Join(cache, "tmp")
	if err := os.MkdirAll(temp, 0o755); err != nil {
		return "", err
	}
	captured, err := terminal.Capture(ctx, []string{app.exe, "build", target, image}, pullBuild, app.build(temp, cache))
	fallback := func(text, failure string) (string, error) {
		record := log.Warn()
		if failure != "" {
			record = record.Str("error", failure)
		}
		record.Msg(text)
		say(text + " Each sandbox downloads " + shown + " as it starts instead.")
		return image, nil
	}
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		if fsx.Exists(target) {
			if err := os.Remove(target); err != nil {
				return "", err
			}
		}
		return fallback("The SIF image was not built within "+strs.Span(pullBuild)+".", "")
	case err != nil:
		return fallback("The SIF image could not be built: "+strs.Sentence(err.Error()), "")
	case captured.Code != 0:
		return fallback("The SIF image could not be built.", strs.Head(captured.Stderr, 500))
	}
	log.Info().Msg("SIF image built successfully")
	say("The SIF image is built.")
	return target, nil
}

// .sif of icebath's own sandbox image, kept by the digest of its Dockerfile: converted from the image Docker builds, through an archive
// for Podman, whose images Apptainer can't read in place, else built with fakeroot from the Apptainer definition of the Dockerfile
func (r *registrant) sandboxSIF(ctx context.Context, cfg *config.Config, app apptainer, say func(string)) (string, error) {
	cache, err := cacheDir(cfg)
	if err != nil {
		return "", err
	}
	target := filepath.Join(cache, "icebath-sandbox-"+sandbox.Digest()[:16]+".sif")
	if fsx.Exists(target) {
		return target, nil
	}
	r.building.Lock()
	defer r.building.Unlock()
	if fsx.Exists(target) {
		return target, nil
	}
	temp := filepath.Join(cache, "tmp")
	if err := os.MkdirAll(temp, 0o755); err != nil {
		return "", err
	}
	progress := func(line string, headline bool) {
		if headline {
			log.Info().Msg(line)
			say("  " + line)
			return
		}
		log.Debug().Msg(line)
	}
	var argv []string
	switch docker := sandbox.Docker(cfg, app.env); {
	case docker != "" && !sandbox.Podman(docker):
		if err := sandbox.Ensure(ctx, docker, app.env, sandbox.Image, progress); err != nil {
			return "", err
		}
		argv = []string{app.exe, "build", target, "docker-daemon://" + sandbox.Image}
	case docker != "":
		if err := sandbox.Ensure(ctx, docker, app.env, sandbox.Image, progress); err != nil {
			return "", err
		}
		archive := filepath.Join(temp, "icebath-sandbox-"+sandbox.Digest()[:16]+".tar")
		defer os.Remove(archive)
		save := []string{docker, "save", "-o", archive, sandbox.Image}
		captured, err := terminal.Capture(ctx, save, sandboxBuild, proc.Environ(app.env))
		if err == nil {
			err = captured.Err(save)
		}
		if err != nil {
			return "", fmt.Errorf("The sandbox image could not be saved for Apptainer: %w", err)
		}
		argv = []string{app.exe, "build", target, "docker-archive://" + archive}
	default:
		definition, err := sandbox.Apptainer()
		if err != nil {
			return "", err
		}
		path := filepath.Join(temp, "icebath-sandbox.def")
		if err := os.WriteFile(path, []byte(definition), 0o644); err != nil {
			return "", err
		}
		defer os.Remove(path)
		argv = []string{app.exe, "build", "--fakeroot", target, path}
	}
	log.Info().Str("source", argv[len(argv)-1]).Str("target", target).Msg("Building the sandbox SIF image (one-time setup)")
	say("Building the sandbox SIF image " + target + " once, which takes a while…")
	captured, err := terminal.Capture(ctx, argv, sandboxBuild, app.build(temp, cache))
	if err != nil {
		return "", fmt.Errorf("The sandbox SIF image could not be built: %w", err)
	}
	if captured.Code != 0 {
		os.Remove(target)
		return "", fmt.Errorf("The sandbox SIF image could not be built: %s", strs.Head(captured.Stderr, 500))
	}
	log.Info().Str("target", target).Msg("Sandbox SIF image built")
	return target, nil
}
