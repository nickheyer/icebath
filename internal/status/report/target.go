// Package report sends this process's status to an address chosen by the hosting deployment: contract v1 bodies cut to an allow-list,
// one POST per report over a fresh connection, a schedule with jitter and receiver-driven backoff, a machine-wide lock so one process
// reports per address, a goodbye before the machine suspends, and one last beat as the process begins to stop.
package report

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// credentialParam is the query parameter of the stamped address that holds the bearer credential.
const credentialParam = "t"

// bearer matches what may follow "Bearer " (RFC 6750). Anything else (a space, CR, LF) would end the header early or start another.
var bearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// Target is the address a report is posted to, without its credential, and the credential sent in the Authorization header.
type Target struct {
	url, credential string
}

// String hides the address and the credential so a Target is safe to log.
func (t Target) String() string {
	return "status report target"
}

// Host returns the host name of the address, which carries no credential.
func (t Target) Host() string {
	address, err := url.Parse(t.url)
	if err != nil {
		return ""
	}
	return address.Hostname()
}

// Parse returns the target of stamped, or false unless stamped is an absolute https address without user info, on a port from 1 to
// 65535 when one is given, whose t query parameter holds exactly one bearer credential. The other query parameters go back out byte for
// byte.
func Parse(stamped string) (Target, bool) {
	address, err := url.Parse(strings.TrimSpace(stamped))
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil || address.Opaque != "" {
		return Target{}, false
	}
	if port := address.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return Target{}, false
		}
	}
	// Split by hand so the other parameters stay byte for byte and a + in the credential stays a +.
	var credentials, rest []string
	for pair := range strings.SplitSeq(address.RawQuery, "&") {
		if pair == "" {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		if key == credentialParam {
			credentials = append(credentials, value)
			continue
		}
		rest = append(rest, pair)
	}
	if len(credentials) != 1 {
		return Target{}, false
	}
	credential, err := url.PathUnescape(credentials[0])
	if err != nil || !bearer.MatchString(credential) {
		return Target{}, false
	}
	address.RawQuery, address.Fragment, address.RawFragment = strings.Join(rest, "&"), "", ""
	return Target{url: address.String(), credential: credential}, true
}
