package app

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// Longest the registrants may take, all together, to say what they have to as the app quits
const partingWait = 5 * time.Second

// Registrant with something to say once the window is gone, such as how to come back to the sessions written to and the work left running
type Parter interface {
	// Lines to print below the app in the terminal, none for nothing to say; own is whether the server the window ran on was this process's
	// own, which ends with it. Honour ctx, which ends at the wait
	Parting(ctx context.Context, own bool) []string
}

// What the registrants that part say, in the order they were registered, a blank line between two of them
func (r *Registry) Parting(ctx context.Context, own bool) []string {
	var out []string
	for _, registrant := range r.registrants {
		parter, ok := registrant.(Parter)
		if !ok {
			continue
		}
		lines := parter.Parting(ctx, own)
		if len(lines) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, lines...)
	}
	return out
}

// Tells the app whether the server the window runs on is this process's own, so what it says as it quits says what ends with it, and what
// it says as it is suspended to the shell what waits with it
func (a *App) Owns(own bool) {
	a.own = own
}

// Prints the goodbye of the style the window wore last, then what the registrants have to say unless the setting is off, once the window
// is gone, after the terminal is given back so it stays in the scrollback; a blank line above it, nothing when none has a word
func (a *App) part(ctx context.Context, settings configv1connect.ConfigServiceClient, out io.Writer) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), partingWait)
	defer cancel()
	var lines []string
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit != nil && kit.Env.Theme.Brand.Goodbye != "" {
		lines = append(lines, kit.Env.Theme.Brand.Goodbye)
	}
	if value, err := Used(ctx, settings, appconfig.Summary, ""); err != nil || On(value) || strings.TrimSpace(value) == "null" {
		if said := a.Parting(ctx, a.own); len(said) > 0 {
			if len(lines) > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, said...)
		}
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(out)
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
}
