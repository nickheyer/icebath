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

// Published describes a release build to publish to the channel archive.
type Published struct {
	// Channel and Sequence parsed from the tag (vX.Y.Z-<channel>.<sequence>).
	Channel  string
	Sequence int64
	// Tag and 40-character hex Commit SHA.
	Tag, Commit string
	// Repository slug in owner/name format.
	Repository string
}

// channelTag matches vX.Y.Z-<channel>.<sequence> release tags.
var channelTag = regexp.MustCompile(`^v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)-([a-z0-9]+(?:-[a-z0-9]+)*)\.([1-9][0-9]*)$`)

// PublishedTo parses channel and sequence from a channel release tag, excluding stable and main tags.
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

// Publish writes the build manifest, updated channel record, and channel index to dir after validating each artifact.
func Publish(dir string, p Published) ([]string, error) {
	if channel, sequence, ok := PublishedTo(p.Tag); !ok || channel != p.Channel || sequence != p.Sequence {
		return nil, fmt.Errorf("Tag %s does not match build %d on channel %s.", p.Tag, p.Sequence, p.Channel)
	}
	if !commitShape.MatchString(p.Commit) {
		return nil, fmt.Errorf("%q is not a 40-character hex commit.", p.Commit)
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
			return nil, fmt.Errorf("Channel %s is retired and cannot publish builds.", p.Channel)
		case kept.Policy != policyRelease:
			return nil, fmt.Errorf("Channel %s follows branch %s and does not publish builds.", p.Channel, kept.Branch)
		case kept.Head != nil && kept.Head.Sequence >= p.Sequence:
			return nil, fmt.Errorf("Channel %s already published build %d, so %s cannot follow it.", p.Channel, kept.Head.Sequence,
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

// index builds the sorted channels/index.json payload from channel records in dir.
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

// encoded marshals value as indented JSON with a trailing newline.
func encoded(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// keep writes data to key under dir, creating parent directories.
func keep(dir, key string, data []byte) error {
	file := filepath.Join(dir, filepath.FromSlash(path.Clean(key)))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0o644)
}
