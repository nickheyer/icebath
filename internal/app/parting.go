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

// Maximum total time that the registrants get to return their parting lines when the app quits
const partingWait = 5 * time.Second

// Registrant with lines to print once the window is gone, such as how to resume each session that got a user message and the work that
// stays running
type Parter interface {
	// Parting returns the lines to print below the app in the terminal, or nil when the registrant has nothing to say. own reports whether
	// the window ran on the server inside this process, which ends with the process. Parting must return once ctx ends at the wait limit
	Parting(ctx context.Context, own bool) []string
}

// Parting returns the parting lines from every registrant that is a Parter, in registration order, with a blank line between two
// registrants
func (r *Registry) Parting(ctx context.Context, own bool) []string {
	var out []string
	for _, registrant := range r.registrants.All() {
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

// part prints the goodbye line from the style that the window used last, then the registrant parting lines unless the summary setting is
// off. It runs once the window is gone and the terminal is restored, so the lines stay in the scrollback. A blank line goes above them,
// and nothing prints when there is no goodbye and no registrant has a line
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
