package terminal

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
)

// Label applied to temporary ownership-transfer helper containers.
const handbackLabel = "icebath-handback"

// Timeouts for listing and removing leftover containers.
const (
	leftWait   = 15 * time.Second
	removeWait = 60 * time.Second
)

// Container describes an icebath-managed Docker or Podman container.
type Container struct {
	ID, Name string
	// Profile label on the container, or the shared key digest.
	Profile string
	Running bool
	// True for temporary ownership-transfer helper containers.
	Handback bool
}

// Left describes icebath containers and image presence on a container runtime.
type Left struct {
	// Display binary path and daemon cache key.
	Program, Daemon string
	Containers      []Container
	Image           bool
	engine          engine
}

// LeftOn inspects the profile's container runtime for icebath containers and the default sandbox image.
func LeftOn(ctx context.Context, host *terminal.Terminal, cfg *config.Config) (Left, bool, error) {
	env := host.ChildEnv(cfg, nil)
	program := sandbox.Docker(cfg, env)
	if program == "" {
		return Left{}, false, nil
	}
	e := engine{program: program, env: env, shown: sandbox.Told(cfg, program)}
	left := Left{Program: e.shown, Daemon: e.daemon(), engine: e}
	for _, filter := range []string{agentLabel + "=1", handbackLabel + "=1"} {
		captured, err := e.capture(ctx, leftWait, "ps", "-a", "--filter", "label="+filter, "--format",
			`{{.ID}}\t{{.Names}}\t{{.State}}\t{{.Label "`+profileLabel+`"}}`)
		if err != nil {
			return Left{}, true, err
		}
		if captured.Code != 0 {
			return Left{}, true, fmt.Errorf("%s failed to list containers: %s", runtimeName(program), strings.TrimSpace(captured.Stderr))
		}
		for _, line := range strings.Split(strings.TrimSpace(captured.Stdout), "\n") {
			fields := strings.Split(line, "\t")
			if len(fields) < 3 || fields[0] == "" {
				continue
			}
			c := Container{ID: fields[0], Name: fields[1], Running: fields[2] == "running" || fields[2] == "restarting" || fields[2] == "paused",
				Handback: filter == handbackLabel+"=1"}
			if len(fields) > 3 {
				c.Profile = fields[3]
			}
			left.Containers = append(left.Containers, c)
		}
	}
	if captured, err := e.capture(ctx, leftWait, "image", "inspect", sandbox.Image, "--format", "{{.Id}}"); err == nil && captured.Code == 0 {
		left.Image = true
	}
	return left, true, nil
}

// Stop stops a container with a 10-second grace period.
func (l Left) Stop(ctx context.Context, id string) error {
	return l.run(ctx, "stop", "-t", "10", id)
}

// Remove force-removes a container and its anonymous volumes.
func (l Left) Remove(ctx context.Context, id string) error {
	return l.run(ctx, "rm", "-f", "-v", id)
}

// RemoveImage deletes the default sandbox image built by icebath.
func (l Left) RemoveImage(ctx context.Context) error {
	return l.run(ctx, "rmi", sandbox.Image)
}

// run executes a runtime subcommand and returns an error if it exits non-zero.
func (l Left) run(ctx context.Context, args ...string) error {
	captured, err := l.engine.capture(ctx, removeWait, args...)
	if err != nil {
		return err
	}
	if captured.Code != 0 {
		return fmt.Errorf("%s %s failed: %s", runtimeName(l.engine.program), args[0], strings.TrimSpace(captured.Stderr))
	}
	return nil
}
