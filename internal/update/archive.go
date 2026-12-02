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

// Most bytes of a file of the channel archive
const archiveLimit = 4 << 20

// Kinds of channels: one that delivers the build its head names, and one that follows a branch
const (
	policyRelease = "release"
	policyBranch  = "branch"
)

// Where the build of a channel's head is described
var (
	manifestKey = regexp.MustCompile(`^channel-builds/[0-9a-f]{32}/build\.json$`)
	digestShape = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// The build a channel names, and the manifest that describes it, pinned by its digest
type head struct {
	Sequence int64  `json:"sequence"`
	Manifest string `json:"manifest"`
	SHA256   string `json:"sha256"`
}

// A channel as its record in the archive says it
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

// The build a head names
type manifest struct {
	Schema     int    `json:"schema"`
	Channel    string `json:"channel"`
	Repository string `json:"repository"`
	Sequence   int64  `json:"sequence"`
	Tag        string `json:"tag"`
	Commit     string `json:"commit"`
	Version    string `json:"version"`
}

// What a channel of the archive comes to: the channel asked, the one it sends its followers to when it is retired, and what that delivers
type resolved struct {
	Asked, Channel string
	Title, About   string
	// The build to take, for a channel of releases; the branch to follow, for one of a branch
	Build  *manifest
	Branch string
	// Version the build must be at least, for a channel retired into another
	Minimum string
	// Signatures of the records and the manifest were checked against a key this build trusts; false when it carries none
	Signed bool
}

// Whether the channel sent its followers to another
func (r resolved) retired() bool {
	return r.Asked != r.Channel
}

// Reads of the channel archive at a base address, for one repository, with no redirect followed
type archive struct {
	base string
	repo repo
	env  httpx.Env
}

// Reads of the channel archive at the base; an error a person reads for an address that can't be one
func newArchive(base string, r repo, env httpx.Env) (*archive, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	switch {
	case err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return nil, fmt.Errorf("%q is no address of a channel archive: give one such as https://example.com/releases.", base)
	case u.Scheme != "https" && !(u.Scheme == "http" && httpx.Loopback(u.Hostname())):
		return nil, fmt.Errorf("The channel archive %s is not reached over https, so its channels are not trusted. Set Channel archive in "+
			"/update to an https address.", base)
	}
	return &archive{base: u.String(), repo: r, env: env}, nil
}

// Bytes of a file of the archive, matched to its digest when one is pinned, and checked against its signature beside it when this build
// carries a key; whether the signature was checked
func (a *archive) read(ctx context.Context, key, digest string) ([]byte, bool, error) {
	body, err := a.fetch(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if digest != "" {
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != digest {
			return nil, false, fmt.Errorf("The file %s of the channel archive is not the one its channel names, so it was not trusted.", key)
		}
	}
	if !install.Keyed() {
		return body, false, nil
	}
	// A signature the archive lacks is said of the file, never passed on as the file missing, which would say there is no such channel
	signature, err := a.fetch(ctx, key+install.SignatureSuffix)
	var unsigned *missingError
	switch {
	case errors.As(err, &unsigned):
		return nil, false, fmt.Errorf("The file %s of the channel archive carries no signature, so it was not trusted.", key)
	case err != nil:
		return nil, false, err
	}
	if err := install.Verify("the file "+key+" of the channel archive", body, signature, time.Time{}); err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// Bytes of a file of the archive, refusing a redirect and a file larger than the archive's files may be
func (a *archive) fetch(ctx context.Context, key string) ([]byte, error) {
	if strings.Contains(key, "..") || strings.HasPrefix(key, "/") || path.Clean(key) != key {
		return nil, fmt.Errorf("%q is no file of the channel archive.", key)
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
		return errors.New("the channel archive may not send icebath elsewhere")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("The channel archive can't be read (%v).", httpx.Unaddressed(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, &missingError{key: key}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("The channel archive answered %d for %s.", resp.StatusCode, key)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, archiveLimit+1))
	if err != nil {
		return nil, fmt.Errorf("The file %s of the channel archive could not be read whole (%v).", key, err)
	}
	if len(body) > archiveLimit {
		return nil, fmt.Errorf("The file %s of the channel archive is larger than any file of it may be.", key)
	}
	return body, nil
}

// A file the archive does not have
type missingError struct {
	key string
}

func (e *missingError) Error() string {
	return "The channel archive has no " + e.key + "."
}

// One JSON object of the archive, every name of it once, nothing after it
func decodeStrict(body []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("more follows the object")
	}
	return nil
}

// The record of a channel, checked: its name, repository, state, kind and head as a record must have them
func (a *archive) record(ctx context.Context, name string) (*channelRecord, bool, error) {
	if err := validChannel(name); err != nil {
		return nil, false, err
	}
	body, signed, err := a.read(ctx, "channels/"+name+".json", "")
	if err != nil {
		var missing *missingError
		if errors.As(err, &missing) {
			return nil, false, fmt.Errorf("There is no channel %s. /update channels lists those there are.", name)
		}
		return nil, false, err
	}
	r, err := readRecord(body, name, a.repo.slug())
	if err != nil {
		return nil, false, err
	}
	return r, signed, nil
}

// The record of a channel as its file holds it, checked: its name, repository, state, kind and head as a record must have them, of the
// repository the slug names. What the release pipeline writes is read back through it too
func readRecord(body []byte, name, slug string) (*channelRecord, error) {
	var r channelRecord
	if err := decodeStrict(body, &r); err != nil {
		return nil, fmt.Errorf("The record of the channel %s does not read: %v.", name, err)
	}
	switch {
	case r.Schema != 1:
		return nil, fmt.Errorf("The record of the channel %s is of a kind this build can't read. Update icebath on the stable channel first.",
			name)
	case r.Name != name:
		return nil, fmt.Errorf("The record of the channel %s names another channel, so it was not trusted.", name)
	case !strings.EqualFold(r.Repository, slug):
		return nil, fmt.Errorf("The channel %s is of the repository %s, not of %s that this icebath updates from.", name, r.Repository, slug)
	case r.State != "active" && r.State != "retired":
		return nil, fmt.Errorf("The record of the channel %s says it is %q, which is no state of a channel.", name, r.State)
	case r.Policy != policyRelease && r.Policy != policyBranch:
		return nil, fmt.Errorf("The record of the channel %s says it delivers %q, which this build can't follow.", name, r.Policy)
	case r.Policy == policyBranch && (r.Branch == "" || strings.Contains(r.Branch, "..") || strings.HasPrefix(r.Branch, "-")):
		return nil, fmt.Errorf("The channel %s follows no branch a release can be built from.", name)
	case r.Head != nil && !r.Head.valid():
		return nil, fmt.Errorf("The head of the channel %s does not read.", name)
	case r.State == "retired" && (r.Retired == nil || validChannel(r.Retired.Destination) != nil || r.Retired.Head == nil ||
		!r.Retired.Head.valid() || r.Retired.Minimum == ""):
		return nil, fmt.Errorf("The channel %s is retired without saying where its followers go.", name)
	}
	return &r, nil
}

// Whether the head names a manifest of the archive by its digest
func (h *head) valid() bool {
	return h.Sequence > 0 && manifestKey.MatchString(h.Manifest) && digestShape.MatchString(h.SHA256)
}

// The manifest a head names, checked against the channel it was read for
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

// The manifest of a build as its file holds it, checked against the channel and the sequence its head names and the repository the slug
// names. What the release pipeline writes is read back through it too
func readManifest(body []byte, channel, slug string, sequence int64) (*manifest, error) {
	var m manifest
	if err := decodeStrict(body, &m); err != nil {
		return nil, fmt.Errorf("The build of the channel %s does not read: %v.", channel, err)
	}
	switch {
	case m.Schema != 1:
		return nil, fmt.Errorf("The build of the channel %s is of a kind this build can't read.", channel)
	case m.Channel != channel || m.Sequence != sequence:
		return nil, fmt.Errorf("The build the channel %s names is not of that channel, so it was not trusted.", channel)
	case !strings.EqualFold(m.Repository, slug):
		return nil, fmt.Errorf("The build of the channel %s is of another repository, so it was not trusted.", channel)
	case !commitShape.MatchString(m.Commit) || m.Tag == "" || !install.Valid(m.Version):
		return nil, fmt.Errorf("The build of the channel %s names no commit, tag and version.", channel)
	case strings.TrimPrefix(m.Tag, "v") != strings.TrimPrefix(m.Version, "v"):
		return nil, fmt.Errorf("The build of the channel %s names a tag of another version, so it was not trusted.", channel)
	}
	return &m, nil
}

// What a channel comes to, a retired one followed to the channel it sends its followers to, whose head pinned by the retirement must be
// one the destination published and of a version at least the one the retirement asks; seen is the newest head this install saw of the
// channel, an older one refused so an older build is never passed off as the newest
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
			return resolved{}, fmt.Errorf("The channel %s is retired into itself.", name)
		}
		if terminal, signed, err = a.record(ctx, destination); err != nil {
			return resolved{}, err
		}
		if terminal.State != "active" || terminal.Policy != policyRelease || terminal.Head == nil {
			return resolved{}, fmt.Errorf("The channel %s is retired into %s, which delivers no release.", name, destination)
		}
		h = asked.Retired.Head
		if h.Sequence > terminal.Head.Sequence {
			return resolved{}, fmt.Errorf("The channel %s is retired into a build %s never published.", name, destination)
		}
		out.Channel, out.Title, out.About, out.Minimum = destination, terminal.Title, terminal.About, asked.Retired.Minimum
		out.Signed = out.Signed && signed
	} else if seen > 0 && h != nil && h.Sequence < seen {
		return resolved{}, fmt.Errorf("The channel %s names an older build than it named before, so it was not trusted.", name)
	}
	if terminal.Policy == policyBranch {
		out.Branch = terminal.Branch
		return out, nil
	}
	if h == nil {
		return resolved{}, fmt.Errorf("The channel %s has published no build yet.", out.Channel)
	}
	built, signed, err := a.manifest(ctx, out.Channel, h)
	if err != nil {
		return resolved{}, err
	}
	if out.Minimum != "" && install.Compare(built.Version, out.Minimum) < 0 {
		return resolved{}, fmt.Errorf("The channel %s is retired into %s %s, older than the %s it asks for.", name, out.Channel, built.Version,
			out.Minimum)
	}
	out.Build, out.Signed = built, out.Signed && signed
	return out, nil
}

// One channel a person may pick
type Channel struct {
	Name, Title, About string
	// Retired into another, which it names
	Into string
}

// Channels the archive lists in its index, besides stable and main, with their titles; none when it lists none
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

// The list of channels of the archive as its index holds it, a person may pick each but stable and main
type channelIndex struct {
	Schema   int          `json:"schema"`
	Channels []indexEntry `json:"channels"`
}

// One channel of the index
type indexEntry struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	About string `json:"about"`
	Into  string `json:"into"`
}

// The channels the index of the archive lists, besides stable and main. What the release pipeline writes is read back through it too
func readIndex(body []byte) ([]Channel, error) {
	var listed channelIndex
	if err := decodeStrict(body, &listed); err != nil || listed.Schema != 1 {
		return nil, errors.New("The list of channels of the channel archive does not read.")
	}
	var out []Channel
	for _, c := range listed.Channels {
		if validChannel(c.Name) == nil && c.Name != Stable && c.Name != Main {
			out = append(out, Channel{Name: c.Name, Title: c.Title, About: c.About, Into: c.Into})
		}
	}
	return out, nil
}
