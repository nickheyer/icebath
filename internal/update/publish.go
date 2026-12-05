package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A build a release published to a channel of the channel archive, as the release pipeline tells it
type Published struct {
	// Channel and place in it the release's tag names, vX.Y.Z-<channel>.<sequence>
	Channel  string
	Sequence int64
	// Tag of the release and the 40 hex digit commit it was built from
	Tag, Commit string
	// Repository of the release as owner/name
	Repository string
}

// Tag of a build of a channel of the archive: a version whose prerelease is the channel's name and the build's place in it
var channelTag = regexp.MustCompile(`^v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)-([a-z0-9]+(?:-[a-z0-9]+)*)\.([1-9][0-9]*)$`)

// Channel and place in it a release tag publishes to, vX.Y.Z-<channel>.<sequence>. false for a stable tag, a build of main, whose
// releases GitHub lists, and any other tag
func PublishedTo(tag string) (string, int64, bool) {
	m := channelTag.FindStringSubmatch(tag)
	if m == nil || m[1] == Main || m[1] == Stable || validChannel(m[1]) != nil {
		return "", 0, false
	}
	sequence, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return m[1], sequence, true
}

// Writes into the channel archive at the folder the build a release published to a channel: its manifest under channel-builds, the head of
// the channel's record moved to it (the record made when the channel has none), and the index of every channel of the archive. Each file is
// read back as an install reads it before it is written, and a head never moves back. The files written, slash separated below the folder,
// which the pipeline signs
func Publish(dir string, p Published) ([]string, error) {
	if channel, sequence, ok := PublishedTo(p.Tag); !ok || channel != p.Channel || sequence != p.Sequence {
		return nil, fmt.Errorf("%s is not the tag for build %d on the channel %s.", p.Tag, p.Sequence, p.Channel)
	}
	if !commitShape.MatchString(p.Commit) {
		return nil, fmt.Errorf("%q is not a 40-digit hex commit.", p.Commit)
	}
	sum := sha256.Sum256([]byte(p.Channel + "/" + strconv.FormatInt(p.Sequence, 10) + "/" + p.Commit))
	key := "channel-builds/" + hex.EncodeToString(sum[:])[:32] + "/build.json"
	built, err := encoded(manifest{Schema: 1, Channel: p.Channel, Repository: p.Repository, Sequence: p.Sequence, Tag: p.Tag,
		Commit: p.Commit, Version: strings.TrimPrefix(p.Tag, "v")})
	if err != nil {
		return nil, err
	}
	if _, err := readManifest(built, p.Channel, p.Repository, p.Sequence); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(built)

	recordKey := "channels/" + p.Channel + ".json"
	record := channelRecord{Schema: 1, Name: p.Channel, Title: strings.ToUpper(p.Channel[:1]) + p.Channel[1:],
		About: "Builds published to the " + p.Channel + " channel", Repository: p.Repository, State: "active", Policy: policyRelease}
	old, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(recordKey)))
	switch {
	case err == nil:
		kept, err := readRecord(old, p.Channel, p.Repository)
		if err != nil {
			return nil, err
		}
		switch {
		case kept.State != "active":
			return nil, fmt.Errorf("The channel %s is retired, so it does not publish builds.", p.Channel)
		case kept.Policy != policyRelease:
			return nil, fmt.Errorf("The channel %s follows the branch %s, so it does not publish builds.", p.Channel, kept.Branch)
		case kept.Head != nil && kept.Head.Sequence >= p.Sequence:
			return nil, fmt.Errorf("The channel %s has published its build %d already, so %s can't follow it.", p.Channel, kept.Head.Sequence,
				p.Tag)
		}
		record = *kept
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	record.Revision++
	record.Head = &head{Sequence: p.Sequence, Manifest: key, SHA256: hex.EncodeToString(digest[:])}
	recorded, err := encoded(record)
	if err != nil {
		return nil, err
	}
	if _, err := readRecord(recorded, p.Channel, p.Repository); err != nil {
		return nil, err
	}
	if err := keep(dir, key, built); err != nil {
		return nil, err
	}
	if err := keep(dir, recordKey, recorded); err != nil {
		return nil, err
	}

	listed, err := index(dir, p.Repository)
	if err != nil {
		return nil, err
	}
	if _, err := readIndex(listed); err != nil {
		return nil, err
	}
	const indexKey = "channels/index.json"
	if err := keep(dir, indexKey, listed); err != nil {
		return nil, err
	}
	return []string{key, recordKey, indexKey}, nil
}

// The index of every channel whose record the archive at the folder holds, by name, each read as an install reads it
func index(dir, repository string) ([]byte, error) {
	entries, err := os.ReadDir(filepath.Join(dir, "channels"))
	if err != nil {
		return nil, err
	}
	listed := channelIndex{Schema: 1, Channels: []indexEntry{}}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || name == "index" || entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, "channels", entry.Name()))
		if err != nil {
			return nil, err
		}
		r, err := readRecord(data, name, repository)
		if err != nil {
			return nil, err
		}
		item := indexEntry{Name: r.Name, Title: r.Title, About: r.About}
		if r.State == "retired" {
			item.Into = r.Retired.Destination
		}
		listed.Channels = append(listed.Channels, item)
	}
	slices.SortFunc(listed.Channels, func(a, b indexEntry) int { return strings.Compare(a.Name, b.Name) })
	return encoded(listed)
}

// A file of the archive as JSON, indented, ending in a line break
func encoded(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Writes a file of the archive at its slash separated key below the folder, its folders made
func keep(dir, key string, data []byte) error {
	file := filepath.Join(dir, filepath.FromSlash(path.Clean(key)))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0o644)
}
