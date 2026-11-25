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

// The release of a repository as its InRelease states it once its signature checks: when it was made and, when it says so, until when it
// may be taken, the architectures it serves and the files of its indexes with their SHA-256 and size, by their path under dists/<suite>
type Release struct {
	Date       time.Time
	ValidUntil time.Time
	Arches     []string
	Files      map[string]File
}

// One file a release names
type File struct {
	SHA256 string
	Size   int64
}

// Layouts of the dates of a release, as RFC 1123 writes them and apt reads them: Termux's ("Tue, 1 Dec 2026 19:15:23 UTC"), then with a
// numeric zone as Debian's archives write them
var releaseDates = []string{"Mon, 2 Jan 2006 15:04:05 MST", "Mon, 2 Jan 2006 15:04:05 -0700"}

// Most a release may be dated ahead of the clock, apt's default for Acquire::Max-FutureTime
const MaxFuture = 10 * time.Second

// The release a clearsigned InRelease states, refused unless a key of the ring signed exactly that text
func Signed(inRelease []byte, keys openpgp.KeyRing) (*Release, error) {
	block, _ := clearsign.Decode(inRelease)
	if block == nil {
		return nil, errors.New("Termux's release is not signed text.")
	}
	if block.ArmoredSignature == nil {
		return nil, errors.New("Termux's release carries no signature.")
	}
	if _, err := openpgp.CheckDetachedSignature(keys, bytes.NewReader(block.Bytes), block.ArmoredSignature.Body); err != nil {
		return nil, errors.New("The signature of Termux's release does not check against the keys Termux's apt trusts on this phone.")
	}
	return ReadRelease(block.Plaintext)
}

// The release a Release text states, as it is, its signature checked elsewhere
func ReadRelease(text []byte) (*Release, error) {
	stanzas, err := Stanzas(bytes.NewReader(text))
	if err != nil {
		return nil, fmt.Errorf("Termux's release does not read: %w", err)
	}
	if len(stanzas) == 0 {
		return nil, errors.New("Termux's release is empty.")
	}
	s := stanzas[0]
	release := &Release{Arches: strings.Fields(s.Field("Architectures")), Files: map[string]File{}}
	if date := s.Field("Date"); date != "" {
		if release.Date, err = releaseTime(date); err != nil {
			return nil, fmt.Errorf("Termux's release is dated %q, which is no date.", date)
		}
	}
	if until := s.Field("Valid-Until"); until != "" {
		if release.ValidUntil, err = releaseTime(until); err != nil {
			return nil, fmt.Errorf("Termux's release is valid until %q, which is no date.", until)
		}
	}
	for _, line := range strings.Split(s.Field("SHA256"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || len(fields[0]) != 64 {
			return nil, fmt.Errorf("Termux's release names %s with a hash or size that does not read.", fields[2])
		}
		release.Files[fields[2]] = File{SHA256: strings.ToLower(fields[0]), Size: size}
	}
	if len(release.Files) == 0 {
		return nil, errors.New("Termux's release names no file with its SHA-256.")
	}
	return release, nil
}

// A date of a release in any of the layouts apt reads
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

// Why the release can't be taken at the time given, nil when it can: past the Valid-Until it names, or dated further ahead of the clock
// than MaxFuture, both of which apt refuses
func (r *Release) Current(now time.Time) error {
	if !r.ValidUntil.IsZero() && now.After(r.ValidUntil) {
		return fmt.Errorf("Termux's release expired on %s.", r.ValidUntil.UTC().Format(time.RFC1123))
	}
	if !r.Date.IsZero() && r.Date.Sub(now) > MaxFuture {
		return fmt.Errorf("Termux's release is dated %s, later than this phone's clock. Check the phone's date and time.",
			r.Date.UTC().Format(time.RFC1123))
	}
	return nil
}

// The keys apt trusts, from the keyrings given (OpenPGP public keys, binary as termux-keyring installs them, or armored as apt takes them
// too); a keyring that does not read is left out, and none that reads is an error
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
		return nil, errors.New("No key Termux's apt trusts could be read.")
	}
	return keys, nil
}
