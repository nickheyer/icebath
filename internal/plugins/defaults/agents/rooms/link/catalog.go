package link

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Seat ID and lowercase hex SHA-256 digest patterns.
var (
	idShape     = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	digestShape = lazyRegexp(`^[0-9a-f]{64}$`)
)

// identifier reports whether text is a valid seat ID.
func identifier(text string) bool {
	return idShape().MatchString(text)
}

// digest reports whether text is a valid lowercase hex SHA-256 digest.
func digest(text string) bool {
	return digestShape().MatchString(text)
}

// digestOf returns the lowercase hex SHA-256 digest of value serialized as JSON.
func digestOf(value any) string {
	encoded, _ := json.Marshal(value)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// refusal wraps a room.Refusal kind with a custom error message.
type refusal struct {
	kind *room.Refusal
	text string
}

func (r *refusal) Error() string { return r.text }

// Is matches target against the wrapped refusal kind.
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

// refused formats a refusal error for kind.
func refused(kind *room.Refusal, format string, args ...any) error {
	return &refusal{kind: kind, text: fmt.Sprintf(format, args...)}
}

// Policy records a local profile permissions snapshot when seated in a remote room.
// Replies are rejected if local settings change until the member is re-seated.
type Policy struct {
	Profile string `json:"profile"`
	// Disabled tools, approval mode, and allow/deny command lists.
	Disabled  []string `json:"disabled"`
	Approvals string   `json:"approvals"`
	Allowed   []string `json:"allowed"`
	Denied    []string `json:"denied"`
	Digest    string   `json:"digest"`
}

// PolicyOf builds a Policy from settings and computes its digest.
func PolicyOf(settings *config.Config) Policy {
	sorted := func(values []string) []string {
		out := slices.Clone(values)
		if out == nil {
			out = []string{}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	policy := Policy{Profile: settings.Profile(), Disabled: sorted(settings.GetStringSlice(toolsconfig.Disabled)),
		Approvals: strings.ToLower(strings.TrimSpace(settings.GetString(approvalsconfig.Mode))),
		Allowed:   sorted(settings.GetStringSlice(approvalsconfig.Allowlist)), Denied: sorted(settings.GetStringSlice(approvalsconfig.Deny))}
	policy.Digest = policy.sum()
	return policy
}

// sum computes the policy digest excluding the Digest field.
func (p Policy) sum() string {
	p.Digest = ""
	return digestOf(p)
}

// Catalog describes a local profile capabilities and endpoint for remote rooms.
type Catalog struct {
	Installation string `json:"installation"`
	Version      int    `json:"version"`
	// Whether the profile accepts reply attachments and its tool policy.
	Files  bool   `json:"files"`
	Policy Policy `json:"policy"`
	// Profile endpoint URL and transport security ("tls" or "loopback"), or Reason if unavailable.
	URL      string `json:"url,omitempty"`
	Security string `json:"security,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Digest   string `json:"digest"`
}

// Codes for a catalog without a profile URL.
const (
	// NoAddress means that the public URL is unset.
	NoAddress = "not_configured"
	// BadAddress indicates the configured public URL cannot be used by remote instances.
	BadAddress = "invalid_configuration"
	// NoApprovals indicates command approvals are disabled, preventing remote room seating.
	NoApprovals = "approvals_off"
)

// sum computes the catalog digest excluding the Digest field.
func (c Catalog) sum() string {
	c.Digest = ""
	return digestOf(c)
}

// CatalogOf builds a Catalog for the profile in settings under installation.
func CatalogOf(settings *config.Config, installation string) Catalog {
	catalog := Catalog{Installation: installation, Version: Version, Files: true, Policy: PolicyOf(settings)}
	switch address, security, err := Address(settings.GetString(serverconfig.PublicURL)); {
	case catalog.Policy.Approvals == approvalsconfig.Off:
		catalog.Reason = NoApprovals
	case strings.TrimSpace(settings.GetString(serverconfig.PublicURL)) == "":
		catalog.Reason = NoAddress
	case err != nil:
		catalog.Reason = BadAddress
	default:
		catalog.URL, catalog.Security = address+"/p/"+url.PathEscape(settings.Profile()), security
	}
	catalog.Digest = catalog.sum()
	return catalog
}

// Check validates a remote Catalog version, identifiers, digests, and URL.
func (c Catalog) Check() error {
	switch {
	case c.Version != Version:
		return refused(room.ErrInvalid, "The remote icebath uses an incompatible room seating version. Update both instances to match.")
	case !identifier(c.Installation) || c.Policy.Profile == "" || !digest(c.Policy.Digest) || c.Policy.sum() != c.Policy.Digest:
		return refused(room.ErrInvalid, "The remote icebath sent an invalid profile catalog.")
	case c.sum() != c.Digest:
		return refused(room.ErrInvalid, "The remote icebath catalog does not match its digest.")
	}
	if c.URL != "" {
		if _, security, err := Address(c.URL); err != nil || security != c.Security {
			return refused(room.ErrInvalid, "The remote icebath advertises an unusable profile address: %s", c.URL)
		}
	}
	return nil
}

// Advice says which local setting to change so rooms on other icebaths can seat the profile in the catalog. It returns "" when nothing
// needs to change.
func (c Catalog) Advice() string {
	switch {
	case c.URL != "":
		return ""
	case c.Reason == NoApprovals:
		return "Profile " + c.Policy.Profile + " runs commands without approval, so rooms on other icebaths cannot seat it. " +
			"Turn approvals back on with /settings " + approvalsconfig.Mode + "."
	case c.Reason == BadAddress:
		return "Other icebaths cannot use the public address set here. It must use https, or http on loopback. Change it with /settings " +
			serverconfig.PublicURL + "."
	}
	return "Other icebaths cannot add your profiles until a public address is set with /settings " + serverconfig.PublicURL + "."
}

// Unreachable returns a user-facing explanation when the catalog from another icebath has no usable address.
func (c Catalog) Unreachable() string {
	switch c.Reason {
	case NoApprovals:
		return "Profile " + c.Policy.Profile + " runs commands without approval, so it cannot join rooms on other icebaths. " +
			"Turn approvals on there with /settings " + approvalsconfig.Mode + "."
	case BadAddress:
		return "Other icebaths cannot use that icebath's public address. It must use https, or http on loopback. Change it there " +
			"with /settings " + serverconfig.PublicURL + "."
	}
	return "That icebath has no public address, so other icebaths cannot reach its profiles. Set a public address there with " +
		"/settings " + serverconfig.PublicURL + "."
}

// Address validates raw as a remote server URL and returns the trimmed URL and security mode ("tls" or "loopback").
func Address(raw string) (string, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(trimmed)
	switch {
	case err != nil || parsed.Host == "" || parsed.User != nil:
		return "", "", fmt.Errorf("%s is not a valid server URL.", raw)
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", "", fmt.Errorf("The address %s cannot include query parameters or fragments.", raw)
	case parsed.Scheme == "https":
		return trimmed, "tls", nil
	case parsed.Scheme == "http" && httpx.Loopback(parsed.Hostname()):
		return trimmed, "loopback", nil
	case parsed.Scheme == "http":
		return "", "", fmt.Errorf("The address %s uses plain http for a non-local host, and remote rooms require https.", raw)
	}
	return "", "", fmt.Errorf("%s is not an http or https URL.", raw)
}
