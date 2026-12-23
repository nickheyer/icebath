package status

import (
	"context"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	statusconfig "github.com/lotekrelay/icebath/v2/internal/status/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Said returns what registrants report about cfg's profile as a Markdown list, one row a line with its notes and nested rows, for a
// feature that answers a command with its own status. The registrants answer as they do in a report: all at once under the report's
// time limit, a registrant that panics or has not answered by then adds nothing, and secrets show only as set, the profile's known
// secret values included wherever they appear. It is empty when they report nothing.
func Said(ctx context.Context, cfg *config.Config, registrants ...Registrant) string {
	var secrets []string
	cancel := func() {}
	if cfg != nil {
		secrets = append(Secrets(cfg), redact.GotOf(cfg.Profile())...)
		ctx, cancel = context.WithTimeout(ctx, cfg.GetDuration(statusconfig.Timeout))
	}
	defer cancel()
	ask := Ask{Config: cfg, Depth: Full}
	var mu sync.Mutex
	answers := make([][]Section, len(registrants))
	closed := false
	var group sync.WaitGroup
	for i, registrant := range registrants {
		group.Go(func() {
			sections, _ := asked(ctx, registrant, ask)
			mu.Lock()
			defer mu.Unlock()
			if !closed {
				answers[i] = sections
			}
		})
	}
	all := make(chan struct{})
	go func() {
		group.Wait()
		close(all)
	}()
	select {
	case <-all:
	case <-ctx.Done():
	}
	mu.Lock()
	// Answers arriving after the time limit are dropped.
	closed = true
	kept := answers
	mu.Unlock()
	var out strings.Builder
	for _, sections := range kept {
		for _, section := range sections {
			for _, row := range shown(section.Rows, Set, secrets) {
				markdown(&out, row, 0)
			}
		}
	}
	return strings.TrimRight(out.String(), "\n")
}
