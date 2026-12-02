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

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Shape of an id of a seat, and of a sha256 digest in lower case hex
var (
	idShape     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	digestShape = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Whether the text is an id of a seat
func identifier(text string) bool {
	return idShape.MatchString(text)
}

// Whether the text is a sha256 digest
func digest(text string) bool {
	return digestShape.MatchString(text)
}

// Sha256 hex of the JSON of a value
func digestOf(value any) string {
	encoded, _ := json.Marshal(value)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// A refusal of the rooms of the kind given, in words of its own, which errors.Is tells as that kind
type refusal struct {
	kind *room.Refusal
	text string
}

func (r *refusal) Error() string { return r.text }

// Whether the target is the refusal of the rooms this one is a kind of, or what that is a kind of
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

// A refusal of the kind in the words given
func refused(kind *room.Refusal, format string, args ...any) error {
	return &refusal{kind: kind, text: fmt.Sprintf(format, args...)}
}

// What a profile of this icebath may do as a member of a room of another icebath, as its settings had it when it was seated: a reply is
// refused once the settings say otherwise, and the room seats it again
type Policy struct {
	Profile string `json:"profile"`
	// Tools the profile goes without, and how it asks before risky commands, with what runs without asking and what never runs
	Disabled  []string `json:"disabled"`
	Approvals string   `json:"approvals"`
	Allowed   []string `json:"allowed"`
	Denied    []string `json:"denied"`
	Digest    string   `json:"digest"`
}

// The policy of a profile as its settings have it now, its digest made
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

// The digest of the policy, the digest itself aside
func (p Policy) sum() string {
	p.Digest = ""
	return digestOf(p)
}

// What this icebath offers of a profile as a member of rooms of other icebaths, which the icebath that seats it keeps and checks again
type Catalog struct {
	Installation string `json:"installation"`
	Version      int    `json:"version"`
	// It takes the files of a reply, and what its profile may do
	Files  bool   `json:"files"`
	Policy Policy `json:"policy"`
	// Address the profile takes the replies of rooms at, and how it is reached there: tls, or loopback on one computer. With none, why
	URL      string `json:"url,omitempty"`
	Security string `json:"security,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Digest   string `json:"digest"`
}

// Why a catalog offers no address
const (
	// Public address is not set
	NoAddress = "not_configured"
	// Public address is set to an address other icebaths can't use
	BadAddress = "invalid_configuration"
	// The profile runs commands without asking, so it takes no seat in rooms of other icebaths
	NoApprovals = "approvals_off"
)

// The digest of the catalog, the digest itself aside
func (c Catalog) sum() string {
	c.Digest = ""
	return digestOf(c)
}

// The catalog this icebath offers of the profile whose settings are given, as the host of rooms of the id given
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

// Refusal of a catalog another icebath gave that is not what it says
func (c Catalog) Check() error {
	switch {
	case c.Version != Version:
		return refused(room.ErrInvalid, "The other icebath seats members another way than this one. Update both to the same icebath.")
	case !identifier(c.Installation) || c.Policy.Profile == "" || !digest(c.Policy.Digest) || c.Policy.sum() != c.Policy.Digest:
		return refused(room.ErrInvalid, "The other icebath told of its profile in a way that does not follow.")
	case c.sum() != c.Digest:
		return refused(room.ErrInvalid, "The catalog of the other icebath does not match its digest.")
	}
	if c.URL != "" {
		if _, security, err := Address(c.URL); err != nil || security != c.Security {
			return refused(room.ErrInvalid, "The other icebath offers its profile at an address that can't be used: %s", c.URL)
		}
	}
	return nil
}

// Why a catalog offers no address, in words a person reads
func (c Catalog) Unreachable() string {
	switch c.Reason {
	case NoApprovals:
		return "The profile " + c.Policy.Profile + " there runs commands without asking, so it takes no seat in rooms of other icebaths. " +
			"Its approvals have to be on there."
	case BadAddress:
		return "The public address of that icebath can't be used by other icebaths. It has to be set to https, or to http on its own computer."
	}
	return "That icebath has no public address set, so other icebaths can't reach its profiles. Set Public address in /settings server there."
}

// The address other icebaths reach a server at as written, with no slash at the end, and how it is reached: tls over https, loopback
// over http to this computer alone. Refused for any other address
func Address(raw string) (string, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(trimmed)
	switch {
	case err != nil || parsed.Host == "" || parsed.User != nil:
		return "", "", fmt.Errorf("%s is no address of a server.", raw)
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", "", fmt.Errorf("The address %s ends at its host and path, with no ? or # part.", raw)
	case parsed.Scheme == "https":
		return trimmed, "tls", nil
	case parsed.Scheme == "http" && httpx.Loopback(parsed.Hostname()):
		return trimmed, "loopback", nil
	case parsed.Scheme == "http":
		return "", "", fmt.Errorf("The address %s is plain http to another computer, and rooms reach other icebaths over https.", raw)
	}
	return "", "", fmt.Errorf("%s is no http or https address.", raw)
}
