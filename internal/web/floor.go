package web

import (
	"context"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// AlwaysBlocked reports whether raw targets a cloud metadata host, link-local address, or ambiguous authority.
// Unparseable URLs are blocked, while unresolved hostnames are allowed.
func AlwaysBlocked(raw string) bool {
	reason, err := ambiguity(raw, true)
	if err != nil {
		log.Warn().Err(err).Msg("Blocked request, unparseable URL (always-blocked floor) " + raw)
		return true
	}
	if reason != "" {
		log.Warn().Str("reason", reason).Msg("Blocked request, ambiguous URL authority (always-blocked floor)")
		return true
	}
	hostname, err := hostOf(raw)
	if err != nil {
		log.Warn().Err(err).Msg("Blocked request, unparseable URL (always-blocked floor) " + raw)
		return true
	}
	if hostname == "" {
		return false
	}
	if slices.Contains(metadataHosts, hostname) {
		log.Warn().Str("host", hostname).Msg("Blocked request to internal hostname (always-blocked floor)")
		return true
	}
	if ip, ok := literal(hostname); ok {
		if metadata(ip) {
			log.Warn().Str("host", hostname).Msg("Blocked request to cloud metadata address (always-blocked floor)")
			return true
		}
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	addresses, err := lookup(ctx, hostname)
	if err != nil {
		return false
	}
	for _, ip := range addresses {
		if metadata(ip) {
			log.Warn().Str("host", hostname).Str("ip", ip.String()).Msg("Blocked request to cloud metadata address (always-blocked floor)")
			return true
		}
	}
	return false
}

var numericHost = lazyRegexp(`^[0-9a-fx.]+$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// MetadataLiteral reports whether a scheme-less URL (such as //169.254.169.254/ in a script) targets a cloud metadata host or address without DNS.
func MetadataLiteral(literalURL string) bool {
	raw := "http://" + strings.ReplaceAll(strings.TrimLeft(literalURL, `/\`), `\`, "/")
	reason, err := ambiguity(raw, true)
	if err != nil {
		return false
	}
	if reason != "" {
		return true
	}
	hostname, err := hostOf(raw)
	if err != nil {
		return false
	}
	if slices.Contains(metadataHosts, hostname) {
		return true
	}
	ip, ok := literal(hostname)
	return ok && metadata(ip)
}

// lenientIPv4 parses an IPv4 address in inet_aton notation (1-4 decimal, octal, or hex components).
func lenientIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	values := make([]uint64, len(parts))
	for i, part := range parts {
		base := 10
		switch {
		case strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X"):
			base, part = 16, part[2:]
		case len(part) > 1 && part[0] == '0':
			base, part = 8, part[1:]
		}
		if part == "" && base != 16 {
			return netip.Addr{}, false
		}
		n := uint64(0)
		if part != "" {
			var err error
			if n, err = strconv.ParseUint(part, base, 32); err != nil {
				return netip.Addr{}, false
			}
		}
		values[i] = n
	}
	var address uint64
	for i, n := range values[:len(values)-1] {
		if n > 255 {
			return netip.Addr{}, false
		}
		address |= n << (24 - 8*i)
	}
	last := values[len(values)-1]
	if room := 32 - 8*(len(values)-1); last >= 1<<room {
		return netip.Addr{}, false
	}
	address |= last
	return netip.AddrFrom4([4]byte{byte(address >> 24), byte(address >> 16), byte(address >> 8), byte(address)}), true
}

// FakeIP reports whether ip falls within the profile's configured fake-IP proxy ranges.
func FakeIP(cfg *config.Config, ip netip.Addr) bool {
	return within(reached(ip), fakeRanges(cfg))
}
