package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a thread is given no other name once Discord said it was renamed too often, when Discord does not say
const renameRest = 10 * time.Minute

// Gives a thread another name. A thread that no longer has the name the host last gave it was named by a person since, and keeps that
// name. Discord lets a thread be renamed twice in ten minutes: a rename past that is given up at once rather than waited out, as the
// host waits on it, and the thread is given no other name until Discord lets it be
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
