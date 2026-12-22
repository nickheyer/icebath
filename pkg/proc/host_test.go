package proc

import (
	"net"
	"net/netip"
	"testing"
)

func TestHasInterfaceAddressNamesOnlyAddressesAnInterfaceOwns(t *testing.T) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	owned := map[netip.Addr]bool{}
	var prefixes []netip.Prefix
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil {
			continue
		}
		owned[prefix.Addr().WithZone("").Unmap()] = true
		prefixes = append(prefixes, prefix)
	}
	for _, prefix := range prefixes {
		addr := prefix.Addr()
		if !HasInterfaceAddress(addr.String()) {
			t.Errorf("HasInterfaceAddress(%s) = false, but an interface owns it", addr)
		}
		if addr.Is6() && addr.IsLinkLocalUnicast() && !HasInterfaceAddress(addr.WithZone("zone").String()) {
			t.Errorf("HasInterfaceAddress(%s) = false, but an interface owns it without the zone", addr.WithZone("zone"))
		}
		if addr.Is4() && !HasInterfaceAddress(netip.AddrFrom16(addr.As16()).String()) {
			t.Errorf("HasInterfaceAddress(%s) = false, but an interface owns it as an IPv4 address", netip.AddrFrom16(addr.As16()))
		}
		// A prefix's network and broadcast addresses belong to no interface unless one owns them as well.
		if !addr.Is4() || prefix.Bits() > 30 {
			continue
		}
		network := prefix.Masked().Addr()
		bytes := network.As4()
		for i := prefix.Bits(); i < 32; i++ {
			bytes[i/8] |= 1 << (7 - i%8)
		}
		broadcast := netip.AddrFrom4(bytes)
		for _, edge := range []netip.Addr{network, broadcast} {
			if !owned[edge] && HasInterfaceAddress(edge.String()) {
				t.Errorf("HasInterfaceAddress(%s) = true, but it is the network or broadcast address in %s, which no interface owns", edge,
					prefix)
			}
		}
	}
	for _, c := range []struct {
		address string
		want    bool
	}{
		{"127.0.0.1", owned[netip.MustParseAddr("127.0.0.1")]},
		{"::1", owned[netip.MustParseAddr("::1")]},
		{"::ffff:127.0.0.1", owned[netip.MustParseAddr("127.0.0.1")]},
		{"192.0.2.1", false},
		{"2001:db8::1", false},
		{"", false},
		{"localhost", false},
		{"127.0.0.1:80", false},
		{"[::1]", false},
		{"not an address", false},
	} {
		if got := HasInterfaceAddress(c.address); got != c.want {
			t.Errorf("HasInterfaceAddress(%q) = %v, want %v", c.address, got, c.want)
		}
	}
}
