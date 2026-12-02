package link

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Most bytes of the prompt and of what a member is told of the room in one dispatch
const (
	maxPrompt       = 256 << 10
	maxInstructions = 64 << 10
)

// One reply a room asks of a member of another icebath: the seat as the grant names it, the try of the task, what the member answers and
// what it is told of the room, and the files it is handed, each sent before the dispatch
type Dispatch struct {
	Version int    `json:"version"`
	Room    string `json:"room"`
	// What the room is called, which the session the member answers in is named after
	Name      string `json:"name"`
	Home      string `json:"home"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	Member    string `json:"member"`
	// Icebath and profile there that answers
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// Task and try the reply is, and the seq of the message it answers
	Task       string `json:"task"`
	Generation int64  `json:"generation"`
	Source     int64  `json:"source"`
	// What the member answers, with its digest, and what it is told of the room and how to answer there
	Prompt       string `json:"prompt"`
	PromptDigest string `json:"prompt_digest"`
	Instructions string `json:"instructions"`
	// Digests of the catalog and of the policy the member was seated under, which the other icebath checks against what it offers now
	Catalog string   `json:"catalog"`
	Policy  string   `json:"policy"`
	Files   []Handed `json:"files,omitempty"`
}

// A file of a dispatch: what it is and the digest of its bytes, which the icebath of the member holds by then
type Handed struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Digest of a prompt
func PromptDigest(prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(sum[:])
}

// Idempotency-Key the dispatch is sent under, the same for every send of one try
func (d Dispatch) Key() string {
	return "room:" + d.Task + ":" + strconv.FormatInt(d.Generation, 10)
}

// Digest of the whole dispatch, by which the icebath of the member tells a second send of a try from another dispatch under its key
func (d Dispatch) Digest() string {
	return digestOf(d)
}

// Refusal of a dispatch that is not well formed, or that the claims of its grant do not name
func (d Dispatch) Check(claims Claims) error {
	switch {
	case d.Version != Version:
		return refused(room.ErrInvalid, "The reply was asked for another version of the way icebaths seat members.")
	case d.Room != claims.Room || d.Home != claims.Home || d.Authority != claims.Authority || d.Epoch != claims.Epoch ||
		d.Member != claims.Member || d.Installation != claims.Installation || d.Profile != claims.Profile:
		return refused(room.ErrGrant, "The reply was asked for another seat than its grant names.")
	case !identifier(d.Task) || d.Generation < 1 || d.Source < 1:
		return refused(room.ErrInvalid, "The reply names no task, try or message of its room.")
	case d.Prompt == "" || len(d.Prompt) > maxPrompt || !utf8.ValidString(d.Prompt) || PromptDigest(d.Prompt) != d.PromptDigest:
		return refused(room.ErrInvalid, "The prompt of the reply is empty, too long, or not the one its digest names.")
	case len(d.Instructions) > maxInstructions || !utf8.ValidString(d.Instructions):
		return refused(room.ErrInvalid, "What the member is told of the room is too long.")
	case !digest(d.Catalog) || !digest(d.Policy):
		return refused(room.ErrInvalid, "The reply names no catalog or policy its member was seated under.")
	case len(d.Files) > room.MaxTaskFiles:
		return refused(room.ErrFile, "A reply is handed %d files at most.", room.MaxTaskFiles)
	}
	var total int64
	for _, file := range d.Files {
		listed := room.File{ID: "att_00000000000000000000000000000000", Kind: file.Kind, Name: file.Name, Size: file.Size, Mime: file.Mime}
		if err := listed.Check(); err != nil {
			return err
		}
		if !digest(file.SHA256) {
			return refused(room.ErrFile, "The file %s of the reply names no sha256 digest.", file.Name)
		}
		total += file.Size
	}
	if total > room.MaxTaskBytes {
		return refused(room.ErrFile, "The files handed to one reply take %d bytes at most together.", room.MaxTaskBytes)
	}
	return nil
}
