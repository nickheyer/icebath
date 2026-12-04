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

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Layout of manifests this icebath writes and reads
const format = 1

// Names of the manifest of a backup and of its signature, the last members of an archive and files of a snapshot's folder
const (
	manifestName  = "manifest.json"
	signatureName = "manifest.sig"
)

// What a backup is, which the archive or the snapshot carries beside what it holds
type Manifest struct {
	Format int `json:"format"`
	// Name of the archive without its ending, or id of the snapshot
	ID   string    `json:"id"`
	Made time.Time `json:"made"`
	// Why it was taken: hand, schedule, update, restore or snapshot
	Reason string `json:"reason"`
	Label  string `json:"label,omitempty"`
	// Version of the icebath that took it, the computer, and where icebath's folder and the user's home were
	Version string `json:"version"`
	Host    string `json:"host"`
	Root    string `json:"root"`
	Home    string `json:"home"`
	// Profiles whose folders it holds, whether what every profile shares, and whether keys and passwords
	Profiles []string `json:"profiles"`
	Shared   bool     `json:"shared"`
	Secrets  bool     `json:"secrets"`
	// Titles the settings left out, files over the size limit of a snapshot, and files that could not be taken with why
	Left    []string `json:"left,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	Failed  []string `json:"failed,omitempty"`
	// A database was over the size limit of a snapshot, so the snapshots before it are not pruned
	Oversized bool    `json:"oversized,omitempty"`
	Members   []Entry `json:"members"`
	// Public key of the installation that signed it
	Key string `json:"key"`
}

// One file a backup holds
type Entry struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Mode     uint32    `json:"mode"`
	Modified time.Time `json:"modified"`
	// SHA-256 of what it holds, hex
	Digest   string `json:"sha256"`
	Kind     string `json:"kind"`
	Database bool   `json:"database,omitempty"`
	Title    string `json:"title,omitempty"`
	// It holds credentials among what is no credential, taken out of it when the backup holds no keys
	Mixed bool `json:"mixed,omitempty"`
	// Text of a link, empty for a file
	Link string `json:"link,omitempty"`
}

// Bytes of the files the manifest lists
func (m *Manifest) Bytes() int64 {
	var n int64
	for _, e := range m.Members {
		n += e.Size
	}
	return n
}

// Whether the part of the name is in the backup
func (m *Manifest) Holds(part string) bool {
	return slices.ContainsFunc(m.Members, func(e Entry) bool { return e.Name == part || strings.HasPrefix(e.Name, part+"/") })
}

// Version of this icebath as its build says it, dev when the build does not
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return strings.TrimPrefix(v, "v")
		}
	}
	return "dev"
}

// A manifest of the reason, with what this computer is
func (b *Backup) manifest(id, reason, label string, p plan) *Manifest {
	host, _ := os.Hostname()
	home, _ := os.UserHomeDir()
	return &Manifest{Format: format, ID: id, Made: time.Now().UTC(), Reason: reason, Label: label, Version: version(), Host: host,
		Root: b.root(), Home: home, Profiles: p.profiles, Shared: p.shared, Secrets: p.secrets, Left: p.left, Skipped: p.skipped,
		Oversized: p.oversized}
}

// File of the key this installation signs its backups with, which no backup ever holds
func (b *Backup) KeyPath() string {
	return filepath.Join(b.own(), "signing.key")
}

// Key this installation signs its backups with, made the first time it is needed, kept for its owner alone
func (b *Backup) key() (ed25519.PrivateKey, error) {
	path := b.KeyPath()
	data, err := os.ReadFile(path)
	if err == nil {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("The backup signing key at %s is unreadable. Move it away and icebath creates a new one. Archives signed "+
				"with the old key then restore as if another installation made them.", path)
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

// Public key of this installation as a manifest names it, empty when there is none yet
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

// The manifest as written and its signature, by this installation's key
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

// Who signed a backup, as its signature and its key stand
type Signer int

const (
	// No signature
	Unsigned Signer = iota
	// A signature that does not hold for the manifest, which changed after it was signed
	Forged
	// Signed by a key neither this installation's nor a trusted one
	Stranger
	// Signed by a key the settings trust
	Trusted
	// Signed by this installation
	Own
)

// Words of who signed a backup, as a user reads them
func (s Signer) String() string {
	switch s {
	case Own:
		return "signed by this installation"
	case Trusted:
		return "signed by a trusted installation"
	case Stranger:
		return "signed by another installation"
	case Forged:
		return "its signature is invalid"
	}
	return "not signed"
}

// Reads a manifest and its signature: the manifest, and who signed it
func (b *Backup) unseal(data, signature []byte) (*Manifest, Signer, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, Unsigned, fmt.Errorf("The backup manifest is unreadable: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	if m.Format > format {
		return nil, Unsigned, fmt.Errorf("The backup was made by a newer icebath (%s) in a layout that this version can't read. Update icebath "+
			"and try again.", m.Version)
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
