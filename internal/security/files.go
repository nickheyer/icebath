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
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reach describes non-owner permissions on a file or directory.
type Reach struct {
	// Read allows reading the file, listing the directory, or traversing into it.
	Read bool
	// Write allows modifying the file, or adding, renaming, and removing directory entries.
	Write bool
	// Who is a user-facing description of the non-owner group or accounts with access.
	Who string
}

// Open reports whether non-owners have any read or write access.
func (r Reach) Open() bool {
	return r.Read || r.Write
}

// Subject returns the capitalized Who label, defaulting to "Others".
func (r Reach) Subject() string {
	return strs.Capital(cmp.Or(r.Who, "others"))
}

// Said formats non-owner permissions as a verb phrase.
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

// Others returns non-owner permissions for path, or zero Reach if path does not exist.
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

// Private restricts path to its owner (plus Administrators and SYSTEM on Windows).
func Private(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return private(path, info.IsDir())
}

// Unwritable removes write access from non-owners while preserving existing read and execute permissions.
func Unwritable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return unwritable(path, info)
}

// Owned reports whether the current user owns path.
func Owned(path string) bool {
	return owned(path)
}

// Replaceable returns the nearest ancestor directory where non-owners can add, rename, or remove entries without sticky-bit protection.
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

// Swappable checks whether non-owners can modify the executable at path or replace it via a writable parent directory.
func Swappable(path, key, what string) ([]Finding, error) {
	path = fsx.Resolved(path)
	var out []Finding
	reach, err := Others(path)
	if err != nil {
		return nil, err
	}
	if reach.Write {
		out = append(out, Finding{Key: key + "file", Severity: High, Title: "Others can modify " + what,
			About: fmt.Sprintf("%s can modify %s and cause arbitrary code execution as your user on next launch.", reach.Subject(), path),
			Fix:   "Restrict write access on " + path + " to your user.", Repairs: "Removes write access on " + path + " from everyone except your user.",
			Repair: func(context.Context) (string, error) {
				if err := Unwritable(path); err != nil {
					return "", err
				}
				return "Restricted write access on " + path + " to your user.", nil
			}})
	}
	folder, err := Replaceable(path)
	if err != nil {
		return nil, err
	}
	if folder != "" {
		finding := Finding{Key: key + "folder", Severity: High, Title: "Others can replace " + what,
			About: fmt.Sprintf("Others can modify %s, which contains %s, allowing them to swap the executable and run code as your user.", folder, path),
			Fix:   "Restrict write access on " + folder + " to your user or administrators, or move the executable to a private directory."}
		if Owned(folder) {
			finding.Repairs = "Removes write access on " + folder + " from everyone except your user."
			finding.Repair = func(context.Context) (string, error) {
				if err := Unwritable(folder); err != nil {
					return "", err
				}
				return "Restricted write access on " + folder + " to your user.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}

// Listening reports whether address accepts connections from non-loopback interfaces.
func Listening(address string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		host = strings.TrimSpace(address)
	}
	return !httpx.Loopback(host)
}

// Cleartext reports whether address uses unencrypted http or ws on a non-loopback host.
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

// Shown redacts credentials, queries, fragments, and long path tokens from address
// while preserving ${NAME} references and DevTools target IDs.
func Shown(address string) string {
	address = strings.TrimSpace(address)
	// Temporarily replace ${NAME} references with unique placeholders before URL parsing and redaction.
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

// pieces splits text into alternating literal segments and ${NAME} references.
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
	devtoolsKind = lazyRegexp(`^[a-z_]+$`)
	// devtoolsTarget matches a DevTools target id: a UUID or 32 hex digits
	devtoolsTarget = lazyRegexp(`^(?:[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}|[0-9A-Fa-f]{32})$`)
)

// tokenless masks path segments of 32+ characters with ***, preserving ${NAME} references and DevTools target IDs.
func tokenless(path string) string {
	// Split each path segment into alternating literal text and ${NAME} references.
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
	kindPattern := devtoolsKind()
	targetPattern := devtoolsTarget()
	for i := 1; i < len(segments); i++ {
		kind := i >= 2 && (kindPattern.MatchString(wholes[i-1]) || config.Reference(wholes[i-1]))
		if kind && wholes[i-2] == "devtools" && targetPattern.MatchString(wholes[i]) {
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
