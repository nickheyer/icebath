package tools

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Starts a Chromium of its own for the profile in a throwaway profile, waits until it answers over DevTools and stops it again, as a check
// that the browser of this computer runs: how long it took to answer, or why it did not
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
