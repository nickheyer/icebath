package gateway

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// storedStops is how many stops a loop file keeps. Only the newest few can change a verdict; the rest are kept to read back later.
const storedStops = 50

// Loop files in the gateway folder of the settings folder.
const (
	// Boots that had interrupted replies to resume, for the restart loop guard.
	bootLoopFile = "restart_loop.json"
	// Stops that sent home chats a stop notice, and the notices delivered, for quieting those notices in a loop.
	noticeLoopFile = "lifecycle_notice_loop.json"
)

// stopChain is the stored record of one loop chain.
type stopChain struct {
	// Times of the stops or boots in the chain, oldest first.
	Boots []time.Time `json:"boots"`
	// Times stop notices of the chain reached a home chat (notice chain only).
	Sent []time.Time `json:"sent,omitempty"`
	// First stop of the chain, which outlives the capped Boots list (notice chain only).
	Start time.Time `json:"start,omitzero"`
}

// loopLimits returns how many chained restarts make a loop (0 turns the guard off) and the widest gap that keeps two restarts in one
// chain. The window floors the gap, so widening it never makes the guard less sensitive.
func (g *Gateway) loopLimits() (int, time.Duration) {
	gap := max(time.Second, g.config.GetDuration(gatewayconfig.LoopWindow), g.config.GetDuration(gatewayconfig.LoopGap))
	return g.config.GetInt(gatewayconfig.LoopRestarts), gap
}

// loopFile returns the path of a loop file.
func (g *Gateway) loopFile(name string) string {
	return filepath.Join(g.config.Dir(), "gateway", name)
}

// readChain reads a loop file, which a byte order mark may lead; a missing or unreadable one is an empty chain, so the guard fails open
// and never wedges.
func readChain(path string) stopChain {
	var chain stopChain
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(bytes.TrimPrefix(data, []byte("\ufeff")), &chain) != nil {
			return stopChain{}
		}
	}
	return chain
}

// writeChain writes a loop file, keeping its newest storedStops entries. A failed write is logged and costs nothing else.
func writeChain(path string, chain stopChain) {
	if len(chain.Boots) > storedStops {
		chain.Boots = chain.Boots[len(chain.Boots)-storedStops:]
	}
	if len(chain.Sent) > storedStops {
		chain.Sent = chain.Sent[len(chain.Sent)-storedStops:]
	}
	data, err := json.Marshal(chain)
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Str("file", path).Msg("Could not record the restart loop chain")
	}
}

// chainEnding returns the unbroken chain of stops leading up to at, oldest first: it walks back while each gap stays within gap, and the
// first wider gap ends it, since older stops are an episode that is over. A stop after at (the clock moved back) counts as adjacent.
func chainEnding(stops []time.Time, at time.Time, gap time.Duration) []time.Time {
	sorted := slices.SortedFunc(slices.Values(stops), func(a, b time.Time) int { return b.Compare(a) })
	var chain []time.Time
	prev := at
	for _, stop := range sorted {
		if stop.After(at) {
			chain = append(chain, stop)
			continue
		}
		if prev.Sub(stop) > gap {
			break
		}
		chain = append(chain, stop)
		prev = stop
	}
	slices.Reverse(chain)
	return chain
}

// Resuming reports whether interrupted replies may resume automatically at this boot. The first call records the boot in the restart
// loop chain, and later calls return the same answer. It is false once the boots chained by gaps no wider than the loop gap reach the
// loop limit: a supervisor that keeps restarting icebath, each time after a resumed reply set off the stop again, is broken out of by
// leaving the interrupted replies waiting, and they continue on the next message someone sends. Call it only at a boot that has
// interrupted replies to resume, so a quiet boot does not lengthen the chain.
func (g *Gateway) Resuming() bool {
	g.lifecycle.resumeOnce.Do(func() {
		limit, gap := g.loopLimits()
		path := g.loopFile(bootLoopFile)
		now := time.Now()
		boots := append(chainEnding(readChain(path).Boots, now, gap), now)
		writeChain(path, stopChain{Boots: boots})
		tripped := limit > 0 && len(boots) >= limit
		g.lifecycle.resumes = !tripped
		if tripped {
			log.Warn().Int("boots", len(boots)).Str("gap", strs.Rounded(gap)).Int("limit", limit).Str("file", path).
				Msg("Restart loop: icebath restarted again and again with interrupted replies to resume, so it does not resume them " +
					"at this boot. They continue on the next message someone sends. If this is wrong, delete the file named here.")
		}
	})
	return g.lifecycle.resumes
}

// noticeLooping records one stop in the home notice chain and reports whether the stop notices this chain already delivered reached the
// loop limit, so this one stays quiet. Every checked stop links the chain, a quiet or undelivered one too, so the loop stays quiet until
// icebath has been up longer than the loop gap; only noticeDelivered spends a slot, so a stop with no chat app connected does not use up
// a notice nobody saw.
func (g *Gateway) noticeLooping() bool {
	limit, gap := g.loopLimits()
	path := g.loopFile(noticeLoopFile)
	now := time.Now()
	stored := readChain(path)
	chain := chainEnding(stored.Boots, now, gap)
	start := now
	if len(chain) > 0 {
		start = chain[0]
		// The stored boots are capped, so a long loop pushes its first stop out of them; the recorded start outlives the cap.
		if !stored.Start.IsZero() && chain[0].Equal(slices.MinFunc(stored.Boots, func(a, b time.Time) int { return a.Compare(b) })) {
			start = minTime(stored.Start, chain[0])
		}
	}
	var sent []time.Time
	if len(chain) > 0 {
		for _, at := range stored.Sent {
			if !at.Before(start) {
				sent = append(sent, at)
			}
		}
	}
	writeChain(path, stopChain{Boots: append(chain, now), Sent: sent, Start: start})
	tripped := limit > 0 && len(sent) >= limit
	if tripped {
		log.Warn().Int("sent", len(sent)).Str("gap", strs.Rounded(gap)).Str("file", path).Msg("Restart loop: home chats were already " +
			"told about several stops close together, so this stop tells them nothing until icebath stays up. If this is wrong, delete " +
			"the file named here.")
	}
	return tripped
}

// noticeDelivered spends one slot of the home notice chain: this stop's notice reached a home chat.
func (g *Gateway) noticeDelivered() {
	path := g.loopFile(noticeLoopFile)
	chain := readChain(path)
	chain.Sent = append(chain.Sent, time.Now())
	writeChain(path, chain)
}

// minTime returns the earlier of a and b.
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
