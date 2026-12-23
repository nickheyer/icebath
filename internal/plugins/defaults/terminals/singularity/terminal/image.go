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

	"github.com/lotekrelay/icebath/v2/internal/config"
	singularityconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Maximum build duration for user images before falling back to pulling on start.
	pullBuild = 10 * time.Minute
	// Maximum build duration for the default icebath sandbox image.
	sandboxBuild = 45 * time.Minute
	// buildPrefix starts the name of a build folder in the image cache (buildFolder).
	buildPrefix = ".build-"
	// staleBuild is the age past which a build folder is one an icebath that ended partway through a build left: no build uses its
	// folder that long, since every step of a build ends within pullBuild or sandboxBuild.
	staleBuild = 24 * time.Hour
)

// buildFolder makes a folder of its own in cache for one build, after removing the folders of builds long ended. An image is built in
// its build folder, beside the files the build reads, and renamed to its path in the cache only once whole: a sandbox starting
// meanwhile, here or in another icebath, never starts from half an image, a build that fails or is cut off leaves nothing at that path,
// and builds in two icebaths never share a file.
func buildFolder(cache string) (string, error) {
	cut := time.Now().Add(-staleBuild)
	old, _ := filepath.Glob(filepath.Join(cache, buildPrefix+"*"))
	for _, folder := range old {
		if info, err := os.Lstat(folder); err == nil && info.ModTime().Before(cut) {
			os.RemoveAll(folder)
		}
	}
	return os.MkdirTemp(cache, buildPrefix)
}

// configured returns the image setting without surrounding spaces.
func configured(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(singularityconfig.Image))
}

// images returns the resolved image reference used to start instances and the unexpanded display form with ${NAME} placeholders preserved.
func images(cfg *config.Config) (used, shown string) {
	given := configured(cfg)
	used, shown = reference(given), cmp.Or(terminal.Written(cfg, singularityconfig.Image), given)
	if used != given {
		shown = "docker://" + shown
	}
	return used, shown
}

// reference normalizes a bare registry image into a docker:// URL while preserving explicit URLs, .sif paths, and existing local paths.
func reference(image string) string {
	if strings.Contains(image, "://") || strings.HasSuffix(image, ".sif") {
		return image
	}
	if fsx.Exists(image) {
		return image
	}
	return "docker://" + image
}

// builtFrom returns the cached .sif file path for a non-default docker:// image URL.
func builtFrom(cache, image string) string {
	return filepath.Join(cache, strings.NewReplacer("/", "-", ":", "-").Replace(strings.TrimPrefix(image, "docker://"))+".sif")
}

// builtIn returns .sif image paths built by icebath inside the configured cache directory.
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

// build returns the profile environment configured with APPTAINER_ and SINGULARITY_ temp and cache directories.
func (a apptainer) build(temp, cache string) []string {
	env := maps.Clone(a.env)
	for _, prefix := range []string{"APPTAINER_", "SINGULARITY_"} {
		env[prefix+"TMPDIR"], env[prefix+"CACHEDIR"] = temp, cache
	}
	return proc.Environ(env)
}

// sif resolves or builds the .sif image for an instance, falling back to direct docker:// pulls on build failure.
// shown is the unexpanded image string for logs and messages.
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
	for _, line := range []string{"Building the SIF image once (this may take a while)...", "  From: " + shown, "  Into: " + target} {
		say(line)
	}
	work, err := buildFolder(cache)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	built := filepath.Join(work, filepath.Base(target))
	captured, err := terminal.Capture(ctx, []string{app.exe, "build", built, image}, pullBuild, app.build(work, cache))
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
		return fallback("The SIF image was not built within "+strs.Span(pullBuild)+".", "")
	case err != nil:
		return fallback("The SIF image could not be built: "+strs.Sentence(err.Error()), "")
	case captured.Code != 0:
		return fallback("The SIF image could not be built.", strs.Head(captured.Stderr, 500))
	}
	if err := os.Rename(built, target); err != nil {
		return fallback("The SIF image could not be built: "+strs.Sentence(err.Error()), "")
	}
	log.Info().Msg("SIF image built successfully")
	say("The SIF image is built.")
	return target, nil
}

// sandboxSIF builds and caches the default icebath sandbox .sif keyed by Dockerfile digest using Docker, a Podman tar archive, or Apptainer fakeroot.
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
	work, err := buildFolder(cache)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	built := filepath.Join(work, filepath.Base(target))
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
		argv = []string{app.exe, "build", built, "docker-daemon://" + sandbox.Image}
	case docker != "":
		if err := sandbox.Ensure(ctx, docker, app.env, sandbox.Image, progress); err != nil {
			return "", err
		}
		archive := filepath.Join(work, "icebath-sandbox-"+sandbox.Digest()[:16]+".tar")
		save := []string{docker, "save", "-o", archive, sandbox.Image}
		captured, err := terminal.Capture(ctx, save, sandboxBuild, proc.Environ(app.env))
		if err == nil {
			err = captured.Err(save)
		}
		if err != nil {
			return "", fmt.Errorf("Failed to save sandbox image for Apptainer: %w", err)
		}
		argv = []string{app.exe, "build", built, "docker-archive://" + archive}
	default:
		definition, err := sandbox.Apptainer()
		if err != nil {
			return "", err
		}
		path := filepath.Join(work, "icebath-sandbox.def")
		if err := os.WriteFile(path, []byte(definition), 0o644); err != nil {
			return "", err
		}
		argv = []string{app.exe, "build", "--fakeroot", built, path}
	}
	log.Info().Str("source", argv[len(argv)-1]).Str("target", target).Msg("Building the sandbox SIF image (one-time setup)")
	say("Building the sandbox SIF image " + target + " once (this may take a while)...")
	captured, err := terminal.Capture(ctx, argv, sandboxBuild, app.build(work, cache))
	if err != nil {
		return "", fmt.Errorf("Failed to build sandbox SIF image: %w", err)
	}
	if captured.Code != 0 {
		return "", fmt.Errorf("Failed to build sandbox SIF image: %s", strings.TrimSpace(captured.Stderr))
	}
	if err := os.Rename(built, target); err != nil {
		return "", fmt.Errorf("Failed to build sandbox SIF image: %w", err)
	}
	log.Info().Str("target", target).Msg("Sandbox SIF image built")
	return target, nil
}
