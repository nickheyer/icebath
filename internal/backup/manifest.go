package backup

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// format is the current backup manifest schema version.
const format = 1

// Filenames for the backup manifest and its Ed25519 signature.
const (
	manifestName  = "manifest.json"
	signatureName = "manifest.sig"
)

// Manifest describes the contents, origin, and signature metadata of a backup archive or snapshot.
type Manifest struct {
	Format int `json:"format"`
	// ID is the archive base name or snapshot ID.
	ID   string    `json:"id"`
	Made time.Time `json:"made"`
	// Reason is the backup trigger: hand, schedule, update, restore, or snapshot.
	Reason string `json:"reason"`
	Label  string `json:"label,omitempty"`
	// Version, host, and directory metadata captured when the backup was created.
	Version string `json:"version"`
	Host    string `json:"host"`
	Root    string `json:"root"`
	Home    string `json:"home"`
	// Included profiles, shared state flag, and secrets flag.
	Profiles []string `json:"profiles"`
	Shared   bool     `json:"shared"`
	Secrets  bool     `json:"secrets"`
	// Excluded titles, size-skipped paths, and per-file errors.
	Left    []string `json:"left,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	Failed  []string `json:"failed,omitempty"`
	// Oversized indicates a database exceeded the snapshot size limit, preventing automatic snapshot pruning.
	Oversized bool    `json:"oversized,omitempty"`
	Members   []Entry `json:"members"`
	// Key is the base64-encoded Ed25519 public key used to sign the manifest.
	Key string `json:"key"`
}

// Entry describes one backed-up file or symlink in Manifest.Members.
type Entry struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Mode     uint32    `json:"mode"`
	Modified time.Time `json:"modified"`
	// Digest is the hex-encoded SHA-256 checksum of the stored payload.
	Digest   string `json:"sha256"`
	Kind     string `json:"kind"`
	Database bool   `json:"database,omitempty"`
	Title    string `json:"title,omitempty"`
	// Mixed marks files that have credentials scrubbed when Secrets is false.
	Mixed bool `json:"mixed,omitempty"`
	// Link holds the symlink target for symlinks, or "" for regular files.
	Link string `json:"link,omitempty"`
}

// Bytes returns the total uncompressed byte size of all members in m.
func (m *Manifest) Bytes() int64 {
	var n int64
	for _, e := range m.Members {
		n += e.Size
	}
	return n
}

// Holds reports whether any member belongs to the top-level part prefix.
func (m *Manifest) Holds(part string) bool {
	return slices.ContainsFunc(m.Members, func(e Entry) bool { return e.Name == part || strings.HasPrefix(e.Name, part+"/") })
}

// version returns the build version without a leading "v", or "dev" if unavailable.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return strings.TrimPrefix(v, "v")
		}
	}
	return "dev"
}

// manifest constructs a Manifest populated with host environment metadata and plan summary.
func (b *Backup) manifest(id, reason, label string, p plan) *Manifest {
	host, _ := os.Hostname()
	home, _ := os.UserHomeDir()
	return &Manifest{Format: format, ID: id, Made: time.Now().UTC(), Reason: reason, Label: label, Version: version(), Host: host,
		Root: b.root(), Home: home, Profiles: p.profiles, Shared: p.shared, Secrets: p.secrets, Left: p.left, Skipped: p.skipped,
		Oversized: p.oversized}
}

// KeyPath returns the path to this installation's Ed25519 backup signing key (never backed up).
func (b *Backup) KeyPath() string {
	return filepath.Join(b.own(), "signing.key")
}

// key loads or generates this installation's Ed25519 private signing key with 0600 permissions.
func (b *Backup) key() (ed25519.PrivateKey, error) {
	path := b.KeyPath()
	data, err := os.ReadFile(path)
	if err == nil {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("The backup signing key at %s is unreadable. Move it aside so icebath can generate a new key. Backups signed "+
				"with the old key will then restore as untrusted.", path)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	_, made, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := fsx.Write(path, []byte(base64.StdEncoding.EncodeToString(made.Seed())+"\n"), 0o600); err != nil {
		return nil, err
	}
	return made, nil
}

// PublicKey returns the base64-encoded Ed25519 public key for this installation, or "" if none exists.
func (b *Backup) PublicKey() string {
	data, err := os.ReadFile(b.KeyPath())
	if err != nil {
		return ""
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return ""
	}
	return base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
}

// seal marshals m and signs it with this installation's Ed25519 key.
func (b *Backup) seal(m *Manifest) ([]byte, []byte, error) {
	key, err := b.key()
	if err != nil {
		return nil, nil, err
	}
	m.Key = base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return data, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)) + "\n"), nil
}

// Signer classifies the signature trust status of a backup.
type Signer int

const (
	// Unsigned indicates no signature or public key is present.
	Unsigned Signer = iota
	// Forged indicates signature verification failed against the manifest bytes.
	Forged
	// Stranger indicates a valid signature from an unrecognized public key.
	Stranger
	// Trusted indicates a valid signature from a key listed in backup.trusted.
	Trusted
	// Own indicates a valid signature from this installation's own key.
	Own
)

// String returns a human-readable description of the Signer trust status.
func (s Signer) String() string {
	switch s {
	case Own:
		return "signed by this installation"
	case Trusted:
		return "signed by a trusted installation"
	case Stranger:
		return "signed by another installation"
	case Forged:
		return "invalid signature"
	}
	return "not signed"
}

// unseal parses a manifest and verifies its signature against this installation's key and trusted keys.
func (b *Backup) unseal(data, signature []byte) (*Manifest, Signer, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, Unsigned, fmt.Errorf("The backup manifest is unreadable: %s.", Shown(strings.TrimSuffix(err.Error(), ".")))
	}
	if m.Format > format {
		return nil, Unsigned, fmt.Errorf("This backup was created by a newer version of icebath (%s) and uses an unsupported format. "+
			"Update icebath and try again.", Shown(m.Version))
	}
	if len(signature) == 0 || m.Key == "" {
		return &m, Unsigned, nil
	}
	key, err := base64.StdEncoding.DecodeString(m.Key)
	sig, sigErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signature)))
	if err != nil || sigErr != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(ed25519.PublicKey(key), data, sig) {
		return &m, Forged, nil
	}
	switch {
	case m.Key == b.PublicKey():
		return &m, Own, nil
	case slices.Contains(b.config.GetStringSlice(backupconfig.Trusted), m.Key):
		return &m, Trusted, nil
	}
	return &m, Stranger, nil
}
