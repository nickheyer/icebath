package terminal

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
)

// Label of the containers that hand the files of a sandbox back
const handbackLabel = "icebath-handback"

// Longest a question to the runtime about what icebath left on it takes, and a stop or removal of one container
const (
	leftWait   = 15 * time.Second
	removeWait = 60 * time.Second
)

// A container icebath made on a runtime
type Container struct {
	ID, Name string
	// Label of the profile it serves: the profile's name, or a shared name with a digest of it
	Profile string
	Running bool
	// It hands the files of a sandbox back, a helper that runs only for that
	Handback bool
}

// What icebath left on the container runtime of a profile: the containers of its sandboxes and their helpers, and whether the image icebath
// builds is there
type Left struct {
	// Runtime as a person is told it, and the key of the daemon it reaches, which tells two runtimes apart
	Program, Daemon string
	Containers      []Container
	Image           bool
	engine          engine
}

// What icebath left on the runtime of the profile of the settings, its own environment naming the daemon; an error a person reads when the
// runtime does not answer, and nothing for a profile with no runtime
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
			return Left{}, true, fmt.Errorf("%s did not list its containers: %s", runtimeName(program), strings.TrimSpace(captured.Stderr))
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

// Stops the container, giving what runs in it ten seconds
func (l Left) Stop(ctx context.Context, id string) error {
	return l.run(ctx, "stop", "-t", "10", id)
}

// Removes the container, its files with it
func (l Left) Remove(ctx context.Context, id string) error {
	return l.run(ctx, "rm", "-f", "-v", id)
}

// Removes the image icebath builds for its sandboxes
func (l Left) RemoveImage(ctx context.Context) error {
	return l.run(ctx, "rmi", sandbox.Image)
}

// Runs the runtime with the arguments, its refusal said as an error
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
