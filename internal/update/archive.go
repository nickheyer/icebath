package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// archiveLimit is the maximum byte size for channel archive files.
const archiveLimit = 4 << 20

// Channel delivery policies.
const (
	policyRelease = "release"
	policyBranch  = "branch"
)

// Patterns for valid channel manifest paths and SHA-256 digests.
var (
	manifestKey = regexp.MustCompile(`^channel-builds/[0-9a-f]{32}/build\.json$`)
	digestShape = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// head points to a pinned channel manifest and its SHA-256 digest.
type head struct {
	Sequence int64  `json:"sequence"`
	Manifest string `json:"manifest"`
	SHA256   string `json:"sha256"`
}

// channelRecord represents a channel definition in the archive.
type channelRecord struct {
	Schema     int    `json:"schema"`
	Name       string `json:"name"`
	Title      string `json:"title"`
	About      string `json:"about"`
	Repository string `json:"repository"`
	State      string `json:"state"`
	Policy     string `json:"policy"`
	Revision   int64  `json:"revision"`
	Head       *head  `json:"head"`
	Branch     string `json:"branch"`
	Retired    *struct {
		Destination string `json:"destination"`
		Minimum     string `json:"minimum"`
		Head        *head  `json:"head"`
	} `json:"retired"`
}

// manifest describes a published channel build.
type manifest struct {
	Schema     int    `json:"schema"`
	Channel    string `json:"channel"`
	Repository string `json:"repository"`
	Sequence   int64  `json:"sequence"`
	Tag        string `json:"tag"`
	Commit     string `json:"commit"`
	Version    string `json:"version"`
}

// resolved describes the resolved channel, build or branch, and trust status.
type resolved struct {
	Asked, Channel string
	Title, About   string
	// Build for release channels; Branch for branch channels.
	Build  *manifest
	Branch string
	// Minimum version required when following a retired channel.
	Minimum string
	// Signed is true when all fetched records and manifests passed signature verification.
	Signed bool
}

// retired reports whether the channel redirected to another channel.
func (r resolved) retired() bool {
	return r.Asked != r.Channel
}

// archive fetches channel metadata from a base URL without following redirects.
type archive struct {
	base string
	repo repo
	env  httpx.Env
}

// newArchive validates base and returns an archive client.
func newArchive(base string, r repo, env httpx.Env) (*archive, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	switch {
	case err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return nil, fmt.Errorf("%q is not a valid channel archive URL, such as https://example.com/releases.", base)
	case u.Scheme != "https" && !(u.Scheme == "http" && httpx.Loopback(u.Hostname())):
		return nil, fmt.Errorf("Channel archive %s must use HTTPS. Set Channel archive in /update to an HTTPS URL.", base)
	}
	return &archive{base: u.String(), repo: r, env: env}, nil
}

// read fetches a channel archive file, verifies its SHA-256 digest if given, and checks its signature when keyed.
func (a *archive) read(ctx context.Context, key, digest string) ([]byte, bool, error) {
	body, err := a.fetch(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if digest != "" {
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != digest {
			return nil, false, fmt.Errorf("Channel archive file %s failed checksum verification.", key)
		}
	}
	if !install.Keyed() {
		return body, false, nil
	}
	// Report missing signatures explicitly instead of returning a missing-channel error.
	signature, err := a.fetch(ctx, key+install.SignatureSuffix)
	var unsigned *missingError
	switch {
	case errors.As(err, &unsigned):
		return nil, false, fmt.Errorf("Channel archive file %s is missing a signature.", key)
	case err != nil:
		return nil, false, err
	}
	if err := install.Verify("channel archive file "+key, body, signature, time.Time{}); err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// fetch downloads an archive file without following redirects and enforces archiveLimit.
func (a *archive) fetch(ctx context.Context, key string) ([]byte, error) {
	if strings.Contains(key, "..") || strings.HasPrefix(key, "/") || path.Clean(key) != key {
		return nil, fmt.Errorf("%q is not a valid channel archive path.", key)
	}
	address := a.base + "/" + key
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", "icebath/"+install.Running().Shown())
	client := httpx.Client(a.env, githubTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("channel archive redirects are not allowed")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("Cannot reach channel archive (%v).", httpx.Unaddressed(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, &missingError{key: key}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("Channel archive returned HTTP %d for %s.", resp.StatusCode, key)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, archiveLimit+1))
	if err != nil {
		return nil, fmt.Errorf("Incomplete read for channel archive file %s (%v).", key, err)
	}
	if len(body) > archiveLimit {
		return nil, fmt.Errorf("Channel archive file %s exceeds the size limit.", key)
	}
	return body, nil
}

// missingError indicates a 404 response from the channel archive.
type missingError struct {
	key string
}

func (e *missingError) Error() string {
	return "Channel archive is missing " + e.key + "."
}

// decodeStrict decodes a single JSON object and rejects unknown fields or trailing data.
func decodeStrict(body []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

// record fetches and validates the channel record for name.
func (a *archive) record(ctx context.Context, name string) (*channelRecord, bool, error) {
	if err := validChannel(name); err != nil {
		return nil, false, err
	}
	body, signed, err := a.read(ctx, "channels/"+name+".json", "")
	if err != nil {
		var missing *missingError
		if errors.As(err, &missing) {
			return nil, false, fmt.Errorf("Unknown channel %s. Run /update channels to list available channels.", name)
		}
		return nil, false, err
	}
	r, err := readRecord(body, name, a.repo.slug())
	if err != nil {
		return nil, false, err
	}
	return r, signed, nil
}

// readRecord parses and validates a channel record JSON payload.
func readRecord(body []byte, name, slug string) (*channelRecord, error) {
	var r channelRecord
	if err := decodeStrict(body, &r); err != nil {
		return nil, fmt.Errorf("Invalid record for channel %s: %v.", name, err)
	}
	switch {
	case r.Schema != 1:
		return nil, fmt.Errorf("Channel %s record uses an unsupported format. Update icebath on the stable channel first.",
			name)
	case r.Name != name:
		return nil, fmt.Errorf("Channel %s record name mismatch.", name)
	case !strings.EqualFold(r.Repository, slug):
		return nil, fmt.Errorf("Channel %s belongs to repository %s, not %s.", name, r.Repository, slug)
	case r.State != "active" && r.State != "retired":
		return nil, fmt.Errorf("Channel %s has invalid state %q.", name, r.State)
	case r.Policy != policyRelease && r.Policy != policyBranch:
		return nil, fmt.Errorf("Channel %s uses unsupported policy %q.", name, r.Policy)
	case r.Policy == policyBranch && (r.Branch == "" || strings.Contains(r.Branch, "..") || strings.HasPrefix(r.Branch, "-")):
		return nil, fmt.Errorf("Channel %s is missing a branch name.", name)
	case r.Head != nil && !r.Head.valid():
		return nil, fmt.Errorf("Channel %s has an invalid head.", name)
	case r.State == "retired" && (r.Retired == nil || validChannel(r.Retired.Destination) != nil || r.Retired.Head == nil ||
		!r.Retired.Head.valid() || r.Retired.Minimum == ""):
		return nil, fmt.Errorf("Channel %s is retired without a valid destination.", name)
	}
	return &r, nil
}

// valid reports whether h contains a valid sequence, manifest path, and digest.
func (h *head) valid() bool {
	return h.Sequence > 0 && manifestKey.MatchString(h.Manifest) && digestShape.MatchString(h.SHA256)
}

// manifest fetches and validates the build manifest referenced by h.
func (a *archive) manifest(ctx context.Context, channel string, h *head) (*manifest, bool, error) {
	body, signed, err := a.read(ctx, h.Manifest, h.SHA256)
	if err != nil {
		return nil, false, err
	}
	m, err := readManifest(body, channel, a.repo.slug(), h.Sequence)
	if err != nil {
		return nil, false, err
	}
	return m, signed, nil
}

// readManifest parses and validates a build manifest JSON payload.
func readManifest(body []byte, channel, slug string, sequence int64) (*manifest, error) {
	var m manifest
	if err := decodeStrict(body, &m); err != nil {
		return nil, fmt.Errorf("Invalid build manifest for channel %s: %v.", channel, err)
	}
	switch {
	case m.Schema != 1:
		return nil, fmt.Errorf("Build manifest for channel %s uses an unsupported format.", channel)
	case m.Channel != channel || m.Sequence != sequence:
		return nil, fmt.Errorf("Build manifest for channel %s has a channel or sequence mismatch.", channel)
	case !strings.EqualFold(m.Repository, slug):
		return nil, fmt.Errorf("Build manifest for channel %s belongs to another repository.", channel)
	case !commitShape.MatchString(m.Commit) || m.Tag == "" || !install.Valid(m.Version):
		return nil, fmt.Errorf("Build manifest for channel %s is missing commit, tag, or version.", channel)
	case strings.TrimPrefix(m.Tag, "v") != strings.TrimPrefix(m.Version, "v"):
		return nil, fmt.Errorf("Build manifest for channel %s has a tag/version mismatch.", channel)
	}
	return &m, nil
}

// resolve loads channel metadata, follows retired channels, checks against the minimum seen sequence to prevent rollbacks, and fetches the
// build manifest.
func (a *archive) resolve(ctx context.Context, name string, seen int64) (resolved, error) {
	asked, signed, err := a.record(ctx, name)
	if err != nil {
		return resolved{}, err
	}
	out := resolved{Asked: name, Channel: name, Title: asked.Title, About: asked.About, Signed: signed}
	terminal, h := asked, asked.Head
	if asked.State == "retired" {
		destination := asked.Retired.Destination
		if destination == name {
			return resolved{}, fmt.Errorf("Channel %s cannot retire into itself.", name)
		}
		if terminal, signed, err = a.record(ctx, destination); err != nil {
			return resolved{}, err
		}
		if terminal.State != "active" || terminal.Policy != policyRelease || terminal.Head == nil {
			return resolved{}, fmt.Errorf("Channel %s retired into %s, which does not deliver releases.", name, destination)
		}
		h = asked.Retired.Head
		if h.Sequence > terminal.Head.Sequence {
			return resolved{}, fmt.Errorf("Channel %s points to an unpublished build on %s.", name, destination)
		}
		out.Channel, out.Title, out.About, out.Minimum = destination, terminal.Title, terminal.About, asked.Retired.Minimum
		out.Signed = out.Signed && signed
	} else if seen > 0 && h != nil && h.Sequence < seen {
		return resolved{}, fmt.Errorf("Channel %s rolled back to an older sequence, so it was rejected.", name)
	}
	if terminal.Policy == policyBranch {
		out.Branch = terminal.Branch
		return out, nil
	}
	if h == nil {
		return resolved{}, fmt.Errorf("Channel %s has no published builds yet.", out.Channel)
	}
	built, signed, err := a.manifest(ctx, out.Channel, h)
	if err != nil {
		return resolved{}, err
	}
	if out.Minimum != "" && install.Compare(built.Version, out.Minimum) < 0 {
		return resolved{}, fmt.Errorf("Channel %s retired into %s %s, which is older than the required %s.", name, out.Channel, built.Version,
			out.Minimum)
	}
	out.Build, out.Signed = built, out.Signed && signed
	return out, nil
}

// Channel describes a selectable update channel.
type Channel struct {
	Name, Title, About string
	// Into is the destination channel when this channel is retired.
	Into string
}

// index fetches custom channels listed in the archive index.
func (a *archive) index(ctx context.Context) ([]Channel, error) {
	body, _, err := a.read(ctx, "channels/index.json", "")
	if err != nil {
		var missing *missingError
		if errors.As(err, &missing) {
			return nil, nil
		}
		return nil, err
	}
	return readIndex(body)
}

// channelIndex represents the archive channels/index.json payload.
type channelIndex struct {
	Schema   int          `json:"schema"`
	Channels []indexEntry `json:"channels"`
}

// indexEntry is one channel entry in channelIndex.
type indexEntry struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	About string `json:"about"`
	Into  string `json:"into"`
}

// readIndex parses the archive channel index, excluding stable and main.
func readIndex(body []byte) ([]Channel, error) {
	var listed channelIndex
	if err := decodeStrict(body, &listed); err != nil || listed.Schema != 1 {
		return nil, errors.New("Invalid channel archive index.")
	}
	var out []Channel
	for _, c := range listed.Channels {
		if validChannel(c.Name) == nil && c.Name != Stable && c.Name != Main {
			out = append(out, Channel{Name: c.Name, Title: c.Title, About: c.About, Into: c.Into})
		}
	}
	return out, nil
}
