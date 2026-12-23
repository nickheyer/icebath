package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default cooldown after Discord rate-limits a thread rename when Retry-After is omitted.
const renameRest = 10 * time.Minute

// Rename updates a thread's title unless a user changed it since the last rename or the thread is in a rate-limit cooldown.
// Discord limits thread renames to twice per 10 minutes, so rate-limited calls return immediately instead of blocking.
func (b *bot) Rename(ctx context.Context, place gateway.Chat, from, to string) error {
	to = strs.Fit(strs.Line(to), threadName, "...")
	if place.Thread == "" || to == "" {
		return nil
	}
	b.mu.Lock()
	resting := time.Now().Before(b.renamed[place.Thread])
	b.mu.Unlock()
	if resting {
		return nil
	}
	if from != "" {
		thread, err := b.channel(place.Thread)
		if err != nil {
			return settled(err)
		}
		if thread.Name != strs.Fit(strs.Line(from), threadName, "...") || thread.Name == to {
			return nil
		}
	}
	renamed, err := b.session.ChannelEdit(place.Thread, &discordgo.ChannelEdit{Name: to}, discordgo.WithContext(ctx),
		discordgo.WithRetryOnRatelimit(false))
	if limited, ok := errors.AsType[*discordgo.RateLimitError](err); ok {
		wait := renameRest
		if limited.RateLimit != nil && limited.TooManyRequests != nil && limited.RetryAfter > 0 {
			wait = limited.RetryAfter
		}
		b.mu.Lock()
		if b.renamed == nil {
			b.renamed = map[string]time.Time{}
		}
		b.renamed[place.Thread] = time.Now().Add(wait)
		b.mu.Unlock()
		return nil
	}
	if err != nil {
		return settled(err)
	}
	b.session.State.ChannelAdd(renamed)
	return nil
}
