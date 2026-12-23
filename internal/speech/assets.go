package speech

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Asset describes a speech asset file (such as a voice or model) downloaded on first use and verified by SHA-256.
type Asset struct {
	Name   string
	URL    string
	SHA256 string
	Size   int64
}

// assets returns the root directory for downloaded speech assets, keyed by digest.
func (s *Speech) assets() string {
	return filepath.Join(s.Dir(), "cache", "fetch")
}

// Assets returns the root directory for downloaded speech assets, alongside which plugins store derived files.
func (s *Speech) Assets() string { return s.assets() }

var assetLocks sync.Map

func lockAsset(digest string) func() {
	mu, _ := assetLocks.LoadOrStore(digest, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// Fetched reports whether asset a is already present on disk with the expected size.
func (s *Speech) Fetched(a Asset) bool {
	info, err := os.Stat(filepath.Join(s.assets(), a.SHA256, a.Name))
	return err == nil && info.Mode().IsRegular() && (a.Size == 0 || info.Size() == a.Size)
}

// File returns the local path to verified asset a, downloading it on first use via env (or direct with system roots if env is nil).
func (s *Speech) File(ctx context.Context, env httpx.Env, a Asset) (string, error) {
	if len(a.SHA256) != sha256.Size*2 || a.Name == "" || a.Name != filepath.Base(a.Name) {
		return "", fmt.Errorf("Download %s is missing a valid filename or checksum.", a.Name)
	}
	defer lockAsset(a.SHA256)()
	path := filepath.Join(s.assets(), a.SHA256, a.Name)
	if s.Fetched(a) {
		return path, nil
	}
	log.Info().Int64("bytes", a.Size).Str("url", a.URL).Msg("downloading " + a.Name)
	download := s.packages.Download(env, []packages.Source{{URL: a.URL, Dest: path, SHA256: strings.ToLower(a.SHA256)}})
	if _, err := download.Run(ctx, nil); err != nil {
		return "", fmt.Errorf("%s could not be downloaded from %s: %w", a.Name, a.URL, err)
	}
	return path, nil
}

// Tree returns the unpacked directory for an archive asset, downloading and extracting it on first use.
func (s *Speech) Tree(ctx context.Context, env httpx.Env, a Asset) (string, error) {
	archive, err := s.File(ctx, env, a)
	if err != nil {
		return "", err
	}
	defer lockAsset(a.SHA256)()
	tree := filepath.Join(filepath.Dir(archive), "tree")
	if fsx.IsDir(tree) {
		return tree, nil
	}
	staging, err := os.MkdirTemp(filepath.Dir(archive), "tree.*.part")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if err := packages.Extract(archive, staging); err != nil {
		return "", fmt.Errorf("%s could not be unpacked: %w", a.Name, err)
	}
	if err := os.Rename(staging, tree); err != nil && !fsx.IsDir(tree) {
		return "", err
	}
	return tree, nil
}
