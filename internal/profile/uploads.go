package profile

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// UploadsFolder is the folder of the settings folder root that holds the archives clients upload for an import or a distribution
// install, one file per upload, until a call takes it or it expires.
const UploadsFolder = "profile-uploads"

// UploadLife is how long an upload that no call took is kept.
const UploadLife = time.Hour

// UploadMost is the largest archive a client may upload, in bytes.
const UploadMost = 8 << 30

// uploadName matches the name Upload gives an upload: 32 lowercase hexadecimal digits.
var uploadName = lazyRegexp(`^[0-9a-f]{32}$`)

// Uploaded describes an archive Upload stored.
type Uploaded struct {
	// ID names the upload in a later Import, Plan or Install.
	ID   string
	Size int64
	// SHA256 is the lowercase hexadecimal SHA-256 of the archive.
	SHA256 string
	// Expires is when the upload is removed if no call took it.
	Expires time.Time
}

// uploads returns the uploads folder of the settings folder.
func (p *Profiles) uploads() string {
	return filepath.Join(p.config.Dir(), UploadsFolder)
}

// Upload stores an archive a client sends from its own computer in parts, each one next returns until it returns io.EOF, and returns the
// ID a later Import, Plan or Install names it by. Uploads older than UploadLife are removed first. An archive larger than UploadMost, or
// than the free space of the disk that holds the uploads folder, is refused and nothing of it is kept.
func (p *Profiles) Upload(next func() ([]byte, error)) (Uploaded, error) {
	dir := p.uploads()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Uploaded{}, Worded("Could not make the uploads folder " + dir + ": " + failure(err) + ".")
	}
	p.sweepUploads()
	var raw [16]byte
	rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	path := filepath.Join(dir, id)
	part := path + ".part"
	file, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Uploaded{}, Worded("Could not store the upload in " + dir + ": " + failure(err) + ".")
	}
	stored := false
	defer func() {
		if !stored {
			// A file already closed answers a second Close with an error and nothing else.
			file.Close()
			os.Remove(part)
		}
	}()
	space := room(dir)
	hash := sha256.New()
	var size int64
	for {
		chunk, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Uploaded{}, err
		}
		size += int64(len(chunk))
		switch {
		case size > UploadMost:
			return Uploaded{}, &ValueError{"The upload is larger than " + strs.Size(float64(UploadMost)) + ", the most icebath takes, " +
				"so nothing of it was kept."}
		case space >= 0 && size > space:
			return Uploaded{}, &ValueError{"The upload is larger than the free space of the disk that holds " + dir + ", so nothing " +
				"of it was kept."}
		}
		if _, err := file.Write(chunk); err != nil {
			return Uploaded{}, Worded("Could not store the upload in " + dir + ": " + failure(err) + ".")
		}
		hash.Write(chunk)
	}
	if size == 0 {
		return Uploaded{}, &ValueError{"The upload is empty. Send the archive in the chunk field of one or more messages."}
	}
	err = file.Sync()
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(part, path)
	}
	if err != nil {
		return Uploaded{}, Worded("Could not store the upload in " + dir + ": " + failure(err) + ".")
	}
	stored = true
	return Uploaded{ID: id, Size: size, SHA256: hex.EncodeToString(hash.Sum(nil)), Expires: time.Now().Add(UploadLife)}, nil
}

// Uploaded returns the path of the upload id on this computer, refusing a name Upload never gives and an upload that is gone.
func (p *Profiles) Uploaded(id string) (string, error) {
	if !uploadName().MatchString(id) {
		return "", &ValueError{"There is no upload " + strconv.Quote(id) + ". Send the archive with ProfileService.Upload and name the " +
			"upload it answers."}
	}
	path := filepath.Join(p.uploads(), id)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) > UploadLife {
		return "", &NotFoundError{"The upload " + id + " is gone: a call used it, or no call took it within " + strs.Span(UploadLife) +
			". Send the archive with ProfileService.Upload again."}
	}
	return path, nil
}

// Discard removes the upload id. An ID Upload never gives names nothing.
func (p *Profiles) Discard(id string) {
	if uploadName().MatchString(id) {
		os.Remove(filepath.Join(p.uploads(), id))
	}
}

// sweepUploads removes uploads, and parts of uploads that never finished, older than UploadLife.
func (p *Profiles) sweepUploads() {
	dir := p.uploads()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) <= UploadLife {
			continue
		}
		os.Remove(filepath.Join(dir, entry.Name()))
	}
}
