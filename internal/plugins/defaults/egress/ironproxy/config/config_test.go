package config

import (
	"net/netip"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/web"
)

func TestDefaultDenyCoversPrivateAndEmbeddedRangesWithoutBlockingPublicNAT64(t *testing.T) {
	deny := DefaultDeny()
	prefixes := make([]netip.Prefix, 0, len(deny))
	seen := map[string]bool{}
	for _, cidr := range deny {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			t.Fatalf("invalid CIDR %q in DefaultDeny: %v", cidr, err)
		}
		if prefix != prefix.Masked() {
			t.Errorf("DefaultDeny entry %q has host bits set", cidr)
		}
		if seen[cidr] {
			t.Errorf("DefaultDeny lists %q twice", cidr)
		}
		seen[cidr] = true
		prefixes = append(prefixes, prefix)
	}
	covered := func(raw string) bool {
		ip := netip.MustParseAddr(raw)
		for _, prefix := range prefixes {
			if prefix.Contains(ip) {
				return true
			}
		}
		return false
	}
	for _, allowed := range []string{"8.8.8.8", "64:ff9b::808:808", "64:ff9b:1::808:808", "::ffff:8.8.8.8"} {
		if covered(allowed) {
			t.Errorf("DefaultDeny unexpectedly covers public address %s", allowed)
		}
	}
	for _, blocked := range []string{"64:ff9b::a00:1", "64:ff9b:1::a9fe:a9fe", "64:ff9b:1:1::808:808", "64:ff9b:1:ff::a00:1", "2002:a00:1::", "fec0::1", "::a9fe:a9fe", "192.0.2.1", "ff02::1"} {
		if !covered(blocked) {
			t.Errorf("DefaultDeny missed unroutable address %s", blocked)
		}
	}
	// The proxy blocks the local-use NAT64 block and the IETF protocol assignment block exactly where the web address guard refuses them.
	for _, raw := range []string{"64:ff9b:1::808:808", "64:ff9b:1::101:101", "64:ff9b:1::a00:1", "64:ff9b:1::c0a8:101", "64:ff9b:1::ffff:ffff",
		"64:ff9b:1:0:0:1::", "64:ff9b:1:a00:0:100::", "64:ff9b:1:1::808:808", "64:ff9b:1:8000::", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff",
		"192.0.0.8", "192.0.0.9", "192.0.0.10", "192.0.0.11", "192.0.0.170", "64:ff9b:1::c000:9", "64:ff9b::c000:a", "64:ff9b:1::c000:b"} {
		if got, want := covered(raw), web.Private(netip.MustParseAddr(raw)); got != want {
			t.Errorf("DefaultDeny covers %s = %v, but the web address guard refuses it = %v", raw, got, want)
		}
	}
}
