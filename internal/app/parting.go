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

// Maximum total time registrants have to return parting summary lines on exit.
const partingWait = 5 * time.Second

// Parter is implemented by registrants that emit summary lines to terminal scrollback on exit.
type Parter interface {
	// Parting returns lines to print after the TUI exits, or nil if none. own is true when running an in-process server.
	// Implementations must respect ctx cancellation at partingWait.
	Parting(ctx context.Context, own bool) []string
}

// Parting collects parting lines from all Parter registrants in registration order, separated by blank lines.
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

// part prints the theme goodbye line and registrant parting lines (unless the summary setting is off) to out after TUI exit.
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
