package gateway

import (
	"math"
	"slices"
	"strconv"
	"time"
)

// Live location refreshes: a refresh becomes input again after the user moves liveMeters from the last position that did, or once
// liveQuiet passed since it. sharesKept bounds the shares tracked.
const (
	liveMeters = 75.0
	liveQuiet  = 15 * time.Minute
	sharesKept = 256
)

// share is the reference point of a live location share: when and where its last input was.
type share struct {
	at                  time.Time
	latitude, longitude float64
}

// meters returns the great-circle distance between two points.
func meters(lat1, lon1, lat2, lon2 float64) float64 {
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp, dl := p2-p1, (lon2-lon1)*math.Pi/180
	h := math.Pow(math.Sin(dp/2), 2) + math.Cos(p1)*math.Cos(p2)*math.Pow(math.Sin(dl/2), 2)
	return 2 * 6_371_000 * math.Asin(math.Sqrt(min(1, h)))
}

// located reports whether a location message is a live refresh that should not become input: the same place too soon. A new message
// always passes and a live one becomes its share's reference point; an edit without a live period is the share stopping and carries
// nothing new; a refresh of a share this process never saw start (its pin already had its turn before a restart) becomes the reference
// silently. Times are Telegram's own edit dates, since handling can lag behind the chat's queue.
func (b *bot) located(m *message) bool {
	key := strconv.FormatInt(m.Chat.ID, 10) + ":" + strconv.FormatInt(m.ID, 10)
	live := m.Location.LivePeriod > 0
	edited := m.EditDate != 0
	b.mu.Lock()
	defer b.mu.Unlock()
	if edited && !live {
		if _, seen := b.shares[key]; seen {
			delete(b.shares, key)
			b.sharing = slices.DeleteFunc(b.sharing, func(each string) bool { return each == key })
		}
		return true
	}
	if !live {
		return false
	}
	now := time.Unix(m.Date, 0)
	if edited {
		now = time.Unix(m.EditDate, 0)
	}
	previous, seen := b.shares[key]
	redundant := edited && (!seen || now.Sub(previous.at) < liveQuiet &&
		meters(previous.latitude, previous.longitude, m.Location.Latitude, m.Location.Longitude) < liveMeters)
	if !redundant || !seen {
		// The share last moved goes to the back, so the eviction past sharesKept takes the share quiet the longest.
		b.sharing = append(slices.DeleteFunc(b.sharing, func(each string) bool { return each == key }), key)
		b.shares[key] = share{at: now, latitude: m.Location.Latitude, longitude: m.Location.Longitude}
		for len(b.sharing) > sharesKept {
			delete(b.shares, b.sharing[0])
			b.sharing = b.sharing[1:]
		}
	}
	return redundant
}
