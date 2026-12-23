package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

// thumbs is the folder caching picker thumbnails, kept outside the pet folders.
const thumbs = ".thumbs"

// thumbPath returns the cache file for a pet's thumbnail drawn from the sheet identified by source.
func (s *Store) thumbPath(name, source string) string {
	sum := sha256.Sum256([]byte(source))
	return filepath.Join(s.dir, thumbs, name+"."+hex.EncodeToString(sum[:])[:12]+".png")
}

// dropThumbs deletes every cached thumbnail of a pet, so a later pet reusing the name never shows a stale one. Names may hold
// dots, so only files named exactly <name>.<12 hex>.png go, never another pet's such as <name>.v2.<hex>.png.
func (s *Store) dropThumbs(name string) {
	found, _ := filepath.Glob(filepath.Join(s.dir, thumbs, name+".*.png"))
	for _, path := range found {
		stamp := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), name+"."), ".png")
		if len(stamp) != 12 || strings.Trim(stamp, "0123456789abcdef") != "" {
			continue
		}
		os.Remove(path)
	}
}

// Thumb returns a small PNG of a pet's first idle frame. It reads the installed pet's sheet, else the sprite sheet at address when
// that address is on the catalog host, since the server never fetches arbitrary client URLs. Thumbnails are cached per sheet.
func (s *Store) Thumb(ctx context.Context, cfg *config.Config, name, address string) ([]byte, error) {
	name = strings.TrimSpace(name)
	if !pet.Valid(name) {
		return nil, errors.New("Specify the name of a pet.")
	}
	var sheet []byte
	source := ""
	if installed, err := s.Find(name); err == nil {
		source = installed.Sheet + "\x00" + Revision(installed.Pet)
		if cached, err := os.ReadFile(s.thumbPath(name, source)); err == nil {
			return cached, nil
		}
		if sheet, err = os.ReadFile(installed.Sheet); err != nil {
			return nil, err
		}
	} else {
		address = strings.TrimSpace(address)
		if address == "" {
			return nil, err
		}
		if !pet.Hosted(address, IndexOf(cfg)) {
			return nil, errors.New("Thumbnails are only fetched from the pet catalog's host.")
		}
		source = address
		if cached, err := os.ReadFile(s.thumbPath(name, source)); err == nil {
			return cached, nil
		}
		if sheet, _, err = fetch(ctx, cfg, address, fetchTime, SheetMost); err != nil {
			return nil, err
		}
	}
	data, err := pet.Thumb(sheet)
	if err != nil {
		return nil, err
	}
	s.dropThumbs(name)
	path := s.thumbPath(name, source)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		fsx.Write(path, data, 0o644)
	}
	return data, nil
}
