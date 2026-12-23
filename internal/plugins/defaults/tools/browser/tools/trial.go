package tools

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Trial launches an ephemeral Chromium instance, waits for its DevTools endpoint, stops it, and returns startup duration.
func (b *Browser) Trial(ctx context.Context, cfg *config.Config) (time.Duration, error) {
	key := "doctor-" + strs.Random(8)
	began := time.Now()
	launched, failure := b.r.launch(ctx, cfg, key, launchOptions{ephemeral: true})
	defer b.r.stopBrowser(cfg, key)
	if launched == nil {
		return 0, errors.New(cmp.Or(failure, "Chromium did not start."))
	}
	return time.Since(began), nil
}
