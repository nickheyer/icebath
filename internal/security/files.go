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
	"strings"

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
	// Who they are, as a user reads it, such as every user of this computer
	Who string
}

// Whether others may do anything with it
func (r Reach) Open() bool {
	return r.Read || r.Write
}

// Who they are as a sentence starts with them, others when nothing names them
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

// Makes the file or folder at the path its owner's alone, as icebath makes its own: only its owner reads and changes it, and on Windows
// the administrators and the system besides
func Private(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return private(path, info.IsDir())
}

// Takes the right to change the file or folder at the path away from everyone but its owner, the administrators and the system, leaving
// what others may read or run of it as it is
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

// The folder closest to the path that others may change the entries of, so they can put another file or folder in its place: the folder
// itself or one above it, a folder whose entries only their owners may remove left out. Empty when there is none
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

// What makes a program icebath runs unsafe to run: others may change the file of it, or what is in the folder it is in, so they swap it for
// one of their own that runs as the user. The key starts the keys of the findings within their check, and what says what the program is,
// such as the icebath program. None when neither is so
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

// Whether a listen address, as host and port, takes connections from other computers: an address with no host or a wildcard one takes
// them on every network of this computer, one of a network this computer is on takes them from that network. A loopback one takes none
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

// The address with any password in it left out, as a finding may name it
func Shown(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" {
		return address
	}
	u.User = nil
	u.RawQuery, u.Fragment = "", ""
	return u.String()
}
