package link

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Byte limits for prompt and room instructions in a single dispatch.
const (
	maxPrompt       = 256 << 10
	maxInstructions = 64 << 10
)

// Dispatch contains the request payload to run a member reply on a remote instance.
type Dispatch struct {
	Version int    `json:"version"`
	Room    string `json:"room"`
	// Room display name used to label the member session.
	Name      string `json:"name"`
	Home      string `json:"home"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	Member    string `json:"member"`
	// Target remote installation and profile.
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// Task, attempt generation, and source message sequence.
	Task       string `json:"task"`
	Generation int64  `json:"generation"`
	Source     int64  `json:"source"`
	// Prompt text, its SHA-256 digest, and room instructions.
	Prompt       string `json:"prompt"`
	PromptDigest string `json:"prompt_digest"`
	Instructions string `json:"instructions"`
	// Catalog and policy digests recorded when the member was seated.
	Catalog string   `json:"catalog"`
	Policy  string   `json:"policy"`
	Files   []Handed `json:"files,omitempty"`
}

// Attachment metadata for a file already uploaded to the remote instance for a dispatch.
type Handed struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// PromptDigest returns the lowercase hex SHA-256 digest of prompt.
func PromptDigest(prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(sum[:])
}

// Key returns the idempotency key for this dispatch attempt.
func (d Dispatch) Key() string {
	return "room:" + d.Task + ":" + strconv.FormatInt(d.Generation, 10)
}

// Digest returns the SHA-256 digest of the full dispatch payload.
func (d Dispatch) Digest() string {
	return digestOf(d)
}

// Check validates the dispatch payload against the seat grant claims.
func (d Dispatch) Check(claims Claims) error {
	switch {
	case d.Version != Version:
		return refused(room.ErrInvalid, "Dispatch uses an incompatible room seating protocol version.")
	case d.Room != claims.Room || d.Home != claims.Home || d.Authority != claims.Authority || d.Epoch != claims.Epoch ||
		d.Member != claims.Member || d.Installation != claims.Installation || d.Profile != claims.Profile:
		return refused(room.ErrGrant, "Dispatch target does not match the seat grant.")
	case !identifier(d.Task) || d.Generation < 1 || d.Source < 1:
		return refused(room.ErrInvalid, "Dispatch is missing a valid task ID, generation, or source sequence.")
	case d.Prompt == "" || len(d.Prompt) > maxPrompt || !utf8.ValidString(d.Prompt) || PromptDigest(d.Prompt) != d.PromptDigest:
		return refused(room.ErrInvalid, "Dispatch prompt is empty, exceeds the size limit, or does not match its digest.")
	case len(d.Instructions) > maxInstructions || !utf8.ValidString(d.Instructions):
		return refused(room.ErrInvalid, "Room instructions exceed the size limit.")
	case !digest(d.Catalog) || !digest(d.Policy):
		return refused(room.ErrInvalid, "Dispatch is missing a valid catalog or policy digest.")
	case len(d.Files) > room.MaxTaskFiles:
		return refused(room.ErrFile, "A dispatch can include at most %d files.", room.MaxTaskFiles)
	}
	var total int64
	for _, file := range d.Files {
		listed := room.File{ID: "att_00000000000000000000000000000000", Kind: file.Kind, Name: file.Name, Size: file.Size, Mime: file.Mime}
		if err := listed.Check(); err != nil {
			return err
		}
		if !digest(file.SHA256) {
			return refused(room.ErrFile, "Attached file %s is missing a valid SHA-256 digest.", file.Name)
		}
		total += file.Size
	}
	if total > room.MaxTaskBytes {
		return refused(room.ErrFile, "Dispatch attachments are limited to %d bytes in total.", room.MaxTaskBytes)
	}
	return nil
}
