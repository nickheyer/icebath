package migrate

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// A model name from another program's setup resolves against the provider's listing: an exact id, then the one chat model with an id that
// contains the name, then the newest matching model by release date. It does not resolve when several match and the listing does not date
// them
func TestMatchResolvesAgainstTheListing(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, time.January, d, 0, 0, 0, 0, time.UTC) }
	rows := []provider.Facts{
		{ID: "vendor/alpha-small-1", Released: day(1)},
		{ID: "vendor/alpha-small-2", Released: day(9)},
		{ID: "vendor/alpha-small-3", Released: day(20), Deprecated: true},
		{ID: "vendor/beta-large", Kind: "chat"},
		{ID: "vendor/beta-embed", Kind: "embedding"},
		{ID: "vendor/gamma-1"},
		{ID: "vendor/gamma-2"},
	}
	for _, c := range []struct {
		written, want string
		ok            bool
	}{
		{"vendor/alpha-small-1", "vendor/alpha-small-1", true},
		{"VENDOR/BETA-LARGE", "vendor/beta-large", true},
		{"beta", "vendor/beta-large", true},
		{"alpha-small", "vendor/alpha-small-2", true},
		{"gamma", "", false},
		{"delta", "", false},
		{"  ", "", false},
	} {
		if got, ok := Match(rows, c.written); got != c.want || ok != c.ok {
			t.Errorf("Match(%q) = %q, %v, want %q, %v", c.written, got, ok, c.want, c.ok)
		}
	}
}
