package profile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// assetsFolder holds a profile's image assets, one canonical file per asset kind.
const assetsFolder = "assets"

// Avatar is the asset kind for a profile's picture, the only kind profiles store.
const Avatar = "avatar"

// assetMost is the largest asset accepted or served, in bytes.
const assetMost = 2_000_000

// assetMagic is one run of bytes an image format starts with, at an offset from the start of the file.
type assetMagic struct {
	at    int
	bytes string
}

// assetFormat pairs a stored file extension with its media type and the magic bytes that identify it. The format is detected from the
// content; a declared type is never trusted.
type assetFormat struct {
	ext, mime string
	magic     []assetMagic
}

// matches reports whether data starts like the format.
func (f assetFormat) matches(data []byte) bool {
	for _, m := range f.magic {
		if len(data) < m.at+len(m.bytes) || !bytes.Equal(data[m.at:m.at+len(m.bytes)], []byte(m.bytes)) {
			return false
		}
	}
	return true
}

// assetFormats lists accepted formats in on-disk lookup order.
var assetFormats = [...]assetFormat{
	{ext: "png", mime: "image/png", magic: []assetMagic{{bytes: "\x89PNG\r\n\x1a\n"}}},
	{ext: "jpg", mime: "image/jpeg", magic: []assetMagic{{bytes: "\xff\xd8\xff"}}},
	{ext: "webp", mime: "image/webp", magic: []assetMagic{{bytes: "RIFF"}, {at: 8, bytes: "WEBP"}}},
}

// Asset is one stored profile asset.
type Asset struct {
	Kind string
	Mime string
	Data []byte
}

// assetKind validates an asset kind, defaulting to the avatar.
func assetKind(kind string) (string, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = Avatar
	}
	if kind != Avatar {
		return "", &ValueError{fmt.Sprintf("Profiles have no %s asset. The only asset is %s.", kind, Avatar)}
	}
	return kind, nil
}

// assetDir returns the asset folder of an existing profile. The folder must be a real directory inside the profile: a link there could
// lead to another profile's files or anywhere else on the computer, so it is refused rather than followed.
func (p *Profiles) assetDir(name string) (string, error) {
	canon, err := Canon(name)
	if err != nil {
		return "", err
	}
	if !p.Exists(canon) {
		return "", missing(canon)
	}
	dir := filepath.Join(p.Dir(canon), assetsFolder)
	switch info, err := os.Lstat(dir); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("could not read %s: %w", dir, err)
	case !info.IsDir():
		return "", &ValueError{fmt.Sprintf("%s is not a folder (it may be a link), so icebath does not read or write assets there. Remove it "+
			"and try again.", dir)}
	}
	return dir, nil
}

// SetAsset stores data as the profile's asset of kind, replacing any earlier file of another format, and returns the detected type.
func (p *Profiles) SetAsset(name, kind string, data []byte) (string, error) {
	kind, err := assetKind(kind)
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", &ValueError{"The image is empty. Send PNG, JPEG, or WebP image data."}
	}
	if len(data) > assetMost {
		return "", &ValueError{fmt.Sprintf("The image is %d bytes, larger than the 2 MB limit. Send a smaller image.", len(data))}
	}
	var format *assetFormat
	for i := range assetFormats {
		if assetFormats[i].matches(data) {
			format = &assetFormats[i]
			break
		}
	}
	if format == nil {
		return "", &ValueError{"The image is not PNG, JPEG, or WebP. Send one of those formats."}
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	dir, err := p.assetDir(name)
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("could not create %s: %w", dir, err)
	}
	// The rename that publishes the file replaces a link of the same name instead of writing through it.
	if err := fsx.Write(filepath.Join(dir, kind+"."+format.ext), data, 0o644); err != nil {
		return "", fmt.Errorf("could not store the %s: %w", kind, err)
	}
	for _, other := range assetFormats {
		if other.ext != format.ext {
			if err := os.Remove(filepath.Join(dir, kind+"."+other.ext)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", fmt.Errorf("could not remove the earlier %s: %w", kind, err)
			}
		}
	}
	return format.mime, nil
}

// ClearAsset deletes the profile's asset of kind and returns how many stored files it removed.
func (p *Profiles) ClearAsset(name, kind string) (int, error) {
	kind, err := assetKind(kind)
	if err != nil {
		return 0, err
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	dir, err := p.assetDir(name)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, format := range assetFormats {
		switch err := os.Remove(filepath.Join(dir, kind+"."+format.ext)); {
		case err == nil:
			removed++
		case !errors.Is(err, fs.ErrNotExist):
			return removed, fmt.Errorf("could not remove the %s: %w", kind, err)
		}
	}
	return removed, nil
}

// AssetOf returns the profile's asset of kind, reporting false when it has none. Only a regular file within the size limit whose content
// matches its format is served, so a link or a file placed there by hand never hands out other data.
func (p *Profiles) AssetOf(name, kind string) (Asset, bool, error) {
	kind, err := assetKind(kind)
	if err != nil {
		return Asset{}, false, err
	}
	dir, err := p.assetDir(name)
	if err != nil {
		return Asset{}, false, err
	}
	for _, format := range assetFormats {
		data, found, err := readAsset(filepath.Join(dir, kind+"."+format.ext), format)
		if err != nil {
			return Asset{}, false, fmt.Errorf("could not read the %s: %w", kind, err)
		}
		if found {
			return Asset{Kind: kind, Mime: format.mime, Data: data}, true, nil
		}
	}
	return Asset{}, false, nil
}

// readAsset reads one stored asset file, reporting false when none is there. It opens the file without following a final link and
// checks the opened file itself, so a link swapped in between the check and the read is never followed.
func readAsset(path string, format assetFormat) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file (it may be a link), so it is not served", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	if !os.SameFile(info, opened) {
		return nil, false, fmt.Errorf("%s changed while it was being read", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, assetMost+1))
	switch {
	case err != nil:
		return nil, false, err
	case len(data) > assetMost:
		return nil, false, fmt.Errorf("%s is larger than the 2 MB asset limit", path)
	case !format.matches(data):
		return nil, false, fmt.Errorf("%s is not a %s image", path, strings.ToUpper(format.ext))
	}
	return data, true, nil
}

// hasAvatar reports whether the profile folder dir holds an avatar in any accepted format, as a regular file in a real assets folder.
func hasAvatar(dir string) bool {
	if info, err := os.Lstat(filepath.Join(dir, assetsFolder)); err != nil || !info.IsDir() {
		return false
	}
	for _, format := range assetFormats {
		if info, err := os.Lstat(filepath.Join(dir, assetsFolder, Avatar+"."+format.ext)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}
