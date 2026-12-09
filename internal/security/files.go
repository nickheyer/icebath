package security

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What people other than the owner of a file or folder may do with it
type Reach struct {
	// They may read it, or for a folder list it or open what is in it
	Read bool
	// They may change it, or for a folder add, rename and remove what is in it
	Write bool
	// Who they are in words a user reads, such as every user of this computer
	Who string
}

// Whether others may do anything with it
func (r Reach) Open() bool {
	return r.Read || r.Write
}

// Subject returns who they are in the form that starts a sentence, and Others when Who is empty
func (r Reach) Subject() string {
	return strs.Capital(cmp.Or(r.Who, "others"))
}

// What others may do, in words: read, change, or read and change
func (r Reach) Said() string {
	switch {
	case r.Read && r.Write:
		return "read and change"
	case r.Write:
		return "change"
	case r.Read:
		return "read"
	}
	return "do nothing with"
}

// What people other than its owner may do with the file or folder at the path. Nothing for a path that is not there
func Others(path string) (Reach, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Reach{}, nil
	}
	if err != nil {
		return Reach{}, err
	}
	return others(path, info)
}

// Private makes the file or folder at the path private to its owner, the way icebath keeps its own files: only its owner reads and changes
// it, and on Windows the administrators and the system do too
func Private(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return private(path, info.IsDir())
}

// Unwritable takes the right to change the file or folder at the path away from everyone but its owner, the administrators and the system.
// Others keep any right to read or run it that they had
func Unwritable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return unwritable(path, info)
}

// Whether the user icebath runs as owns the file or folder at the path, so it may change who else may do what with it
func Owned(path string) bool {
	return owned(path)
}

// Replaceable returns the folder closest to the path where others may add, rename and remove entries, so they can put another file or
// folder in its place: the folder itself or one above it. A folder where only the owner of an entry may remove it does not count. It
// returns an empty path when no such folder exists
func Replaceable(path string) (string, error) {
	path, err := filepath.Abs(fsx.Resolved(path))
	if err != nil {
		return "", err
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		open, err := replaceable(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if open {
			return dir, nil
		}
		if parent := filepath.Dir(dir); parent == dir {
			return "", nil
		}
	}
}

// Swappable returns the findings for a program icebath runs that others can swap for one they wrote, which then runs as the user: others
// may change its file, or the contents of its folder. Key starts the key for each finding within its check, and what describes the
// program, such as the icebath program. It returns nil when others can do neither
func Swappable(path, key, what string) ([]Finding, error) {
	path = fsx.Resolved(path)
	var out []Finding
	reach, err := Others(path)
	if err != nil {
		return nil, err
	}
	if reach.Write {
		out = append(out, Finding{Key: key + "file", Severity: High, Title: "Others can change " + what,
			About: fmt.Sprintf("%s may change %s, so they can make it run anything the next time it starts, as you.", reach.Subject(), path),
			Fix:   "Let only you change " + path + ".", Repairs: "Takes the right to change " + path + " away from everyone but you.",
			Repair: func(context.Context) (string, error) {
				if err := Unwritable(path); err != nil {
					return "", err
				}
				return "Only you may change " + path + " now.", nil
			}})
	}
	folder, err := Replaceable(path)
	if err != nil {
		return nil, err
	}
	if folder != "" {
		finding := Finding{Key: key + "folder", Severity: High, Title: "Others can put another program in place of " + what,
			About: fmt.Sprintf("Others may change the contents of %s, which contains %s, so they can swap the program for their own, which then "+
				"runs as you.", folder, path),
			Fix: "Restrict changes to " + folder + " to you or the administrators, or move the program to your own folder."}
		if Owned(folder) {
			finding.Repairs = "Takes the right to change what is in " + folder + " away from everyone but you."
			finding.Repair = func(context.Context) (string, error) {
				if err := Unwritable(folder); err != nil {
					return "", err
				}
				return "Only you may change what is in " + folder + " now.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}

// Listening reports whether a listen address, given as host and port, takes connections from other computers. An address with no host or
// a wildcard host takes them on every network this computer is on, an address on one network takes them only from that network, and a
// loopback address takes them only from this computer
func Listening(address string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		host = strings.TrimSpace(address)
	}
	return !httpx.Loopback(host)
}

// Whether an address is reached unencrypted on another computer: http or ws to a host that is not this computer's loopback, where what
// goes over it, keys and passwords too, can be read on the way
func Cleartext(address string) bool {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		return !httpx.Loopback(u.Hostname())
	}
	return false
}

// Shown returns the address for a finding to show: the scheme, host and path without the user info, the query and the fragment. Each run
// of 32 characters or more in a path segment becomes *** unless the segment is a DevTools target id after /devtools/<kind>/, and the
// redaction masks every secret it knows whatever the profile says, the values every profile keeps as secrets too, because a service may
// take its key in any of these places and a finding is shown and kept. A ${NAME} reference names a variable or a secret store and holds
// no secret, so it shows as written wherever it stands in what is shown: nothing inside it cuts the address, no escaping changes it, and it
// counts toward no run. An address that does not parse with a host loses the text up to its last @ and from its first ? or #
func Shown(address string) string {
	address = strings.TrimSpace(address)
	// Each reference is swapped for a stand-in of plain letters and digits while the address is cut into its parts, and goes back in
	// before the masking. Every stand-in starts and ends with a marker that the address holds in neither case, so no text of the address
	// reads as a stand-in, not even a scheme that the parse writes in lower case
	parts := pieces(address)
	marker := "zq"
	for strings.Contains(strings.ToLower(address), marker) {
		marker += "q"
	}
	var placed strings.Builder
	var back []string
	for i, part := range parts {
		if i%2 == 0 {
			placed.WriteString(part)
			continue
		}
		stand := marker + strconv.Itoa(i/2) + marker
		placed.WriteString(stand)
		back = append(back, stand, part)
	}
	written := strings.NewReplacer(back...)
	text := placed.String()
	if u, err := url.Parse(text); err == nil && u.Host != "" {
		path := u.EscapedPath()
		u.User, u.Path, u.RawPath, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", "", "", false, "", ""
		return redact.Text("", written.Replace(u.String())+tokenless(written.Replace(path)), redact.Mode{Force: true})
	}
	head, rest, divided := strings.Cut(text, "//")
	if divided {
		head += "//"
	} else {
		head, rest = "", text
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		rest = rest[:end]
	}
	return redact.Text("", written.Replace(head)+tokenless(written.Replace(rest)), redact.Mode{Force: true})
}

// pieces cuts the text into its literal text and its references in turn, each reference the way config.yaml reads one (config.Referencing):
// ${ up to the first } after it, with something between. Every odd piece is a reference, and every even piece is the literal text before,
// between or after them, empty where two references touch or at an end
func pieces(text string) []string {
	var out []string
	from, at := 0, 0
	for {
		start := strings.Index(text[at:], "${")
		if start < 0 {
			break
		}
		start += at
		end := strings.IndexByte(text[start+2:], '}')
		if end < 0 {
			break
		}
		end += start + 3
		if !config.Referencing(text[start:end]) {
			at = start + 1
			continue
		}
		out = append(out, text[from:start], text[start:end])
		from, at = end, end
	}
	return append(out, text[from:])
}

var (
	// devtoolsKind matches the kind in a /devtools/<kind>/ path, such as browser or page
	devtoolsKind = regexp.MustCompile(`^[a-z_]+$`)
	// devtoolsTarget matches a DevTools target id: a UUID or 32 hex digits
	devtoolsTarget = regexp.MustCompile(`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-9A-Fa-f]{32})$`)
)

// tokenless returns the path with *** in place of each run of 32 characters or more that a segment after the first has outside its
// references, keeping a DevTools target id after /devtools/<kind>/, where the kind may be a reference too. A reference stays as written
// whatever its length, and a slash inside one does not end its segment. The first segment is empty in a parsed path and the host in an
// address that did not parse
func tokenless(path string) string {
	// Each segment as its pieces: its literal text and its references in turn, a reference at every odd place
	segments := [][]string{{""}}
	for i, piece := range pieces(path) {
		last := len(segments) - 1
		if i%2 == 1 {
			segments[last] = append(segments[last], piece, "")
			continue
		}
		cut := strings.Split(piece, "/")
		segments[last][len(segments[last])-1] += cut[0]
		for _, part := range cut[1:] {
			segments = append(segments, []string{part})
		}
	}
	wholes := make([]string, len(segments))
	for i, segment := range segments {
		wholes[i] = strings.Join(segment, "")
	}
	for i := 1; i < len(segments); i++ {
		kind := i >= 2 && (devtoolsKind.MatchString(wholes[i-1]) || config.Reference(wholes[i-1]))
		if kind && wholes[i-2] == "devtools" && devtoolsTarget.MatchString(wholes[i]) {
			continue
		}
		for j := 0; j < len(segments[i]); j += 2 {
			if utf8.RuneCountInString(segments[i][j]) >= 32 {
				segments[i][j] = "***"
			}
		}
		wholes[i] = strings.Join(segments[i], "")
	}
	return strings.Join(wholes, "/")
}
