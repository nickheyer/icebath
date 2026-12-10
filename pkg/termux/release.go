package termux

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/openpgp"
	"golang.org/x/crypto/openpgp/clearsign"
)

// Release contains metadata and SHA-256 file entries parsed from a Termux InRelease or Release file.
type Release struct {
	Date       time.Time
	ValidUntil time.Time
	Arches     []string
	Files      map[string]File
}

// File records the SHA-256 digest and byte size of an index file in a Release.
type File struct {
	SHA256 string
	Size   int64
}

// releaseDates lists RFC 1123 date layouts accepted by apt.
var releaseDates = []string{"Mon, 2 Jan 2006 15:04:05 MST", "Mon, 2 Jan 2006 15:04:05 -0700"}

// MaxFuture matches apt's Acquire::Max-FutureTime clock skew tolerance.
const MaxFuture = 10 * time.Second

// Signed verifies a clearsigned InRelease payload against keys and parses its Release metadata.
func Signed(inRelease []byte, keys openpgp.KeyRing) (*Release, error) {
	block, _ := clearsign.Decode(inRelease)
	if block == nil {
		return nil, errors.New("Termux release is not clearsigned text")
	}
	if block.ArmoredSignature == nil {
		return nil, errors.New("Termux release is missing a signature")
	}
	if _, err := openpgp.CheckDetachedSignature(keys, bytes.NewReader(block.Bytes), block.ArmoredSignature.Body); err != nil {
		return nil, errors.New("Termux release signature failed verification against trusted apt keys")
	}
	return ReadRelease(block.Plaintext)
}

// ReadRelease parses an unsigned Release payload.
func ReadRelease(text []byte) (*Release, error) {
	stanzas, err := Stanzas(bytes.NewReader(text))
	if err != nil {
		return nil, fmt.Errorf("unreadable Termux release: %w", err)
	}
	if len(stanzas) == 0 {
		return nil, errors.New("Termux release is empty")
	}
	s := stanzas[0]
	release := &Release{Arches: strings.Fields(s.Field("Architectures")), Files: map[string]File{}}
	if date := s.Field("Date"); date != "" {
		if release.Date, err = releaseTime(date); err != nil {
			return nil, fmt.Errorf("Termux release has invalid Date %q", date)
		}
	}
	if until := s.Field("Valid-Until"); until != "" {
		if release.ValidUntil, err = releaseTime(until); err != nil {
			return nil, fmt.Errorf("Termux release has invalid Valid-Until %q", until)
		}
	}
	for _, line := range strings.Split(s.Field("SHA256"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || len(fields[0]) != 64 {
			return nil, fmt.Errorf("Termux release entry %s has an invalid hash or size", fields[2])
		}
		release.Files[fields[2]] = File{SHA256: strings.ToLower(fields[0]), Size: size}
	}
	if len(release.Files) == 0 {
		return nil, errors.New("Termux release is missing a SHA256 file list")
	}
	return release, nil
}

// releaseTime parses a Release date using releaseDates.
func releaseTime(text string) (time.Time, error) {
	var err error
	for _, layout := range releaseDates {
		var t time.Time
		if t, err = time.Parse(layout, text); err == nil {
			return t, nil
		}
	}
	return time.Time{}, err
}

// Current validates that r is neither expired nor dated further ahead of now than MaxFuture.
func (r *Release) Current(now time.Time) error {
	if !r.ValidUntil.IsZero() && now.After(r.ValidUntil) {
		return fmt.Errorf("Termux release expired on %s.", r.ValidUntil.UTC().Format(time.RFC1123))
	}
	if !r.Date.IsZero() && r.Date.Sub(now) > MaxFuture {
		return fmt.Errorf("Termux release date %s is ahead of the device clock; check the date and time.",
			r.Date.UTC().Format(time.RFC1123))
	}
	return nil
}

// Keys parses binary or armored OpenPGP keyrings, ignoring unreadable rings and failing if no keys load.
func Keys(keyrings ...[]byte) (openpgp.EntityList, error) {
	var keys openpgp.EntityList
	for _, ring := range keyrings {
		found, err := openpgp.ReadKeyRing(bytes.NewReader(ring))
		if err != nil {
			found, err = openpgp.ReadArmoredKeyRing(bytes.NewReader(ring))
		}
		if err == nil {
			keys = append(keys, found...)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("no readable trusted Termux apt keys found")
	}
	return keys, nil
}
