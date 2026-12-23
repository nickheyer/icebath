//go:build unix

package client

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// pointerLongest bounds the size of a pointer file that is read.
const pointerLongest = 4096

// Permission bits that no socket, pointer or fallback folder in the control channel may carry, because those nodes belong to this
// account alone, and the modes that repair them.
const (
	otherAccounts fs.FileMode = 0o077
	privateFolder             = "700"
	privateFile               = "600"
)

// Reasons an Unsafe gives.
const (
	reasonPath    = "unsafe_control_path"
	reasonMode    = "unsafe_control_permissions"
	reasonPointer = "invalid_control_pointer"
)

// inspect checks that the control channel for dir is one this account alone controls, the way the server checks before it mints a
// ticket: the settings folder and every node in the channel belong to this account, and no other account can write the folder or
// reach the socket. It returns nil when nothing is wrong or nothing is there to check.
func inspect(dir string) *Unsafe {
	// A settings folder reached through a link is judged where it really is.
	dir = fsx.Resolved(filepath.Clean(dir))
	if found := folder(dir); found != nil {
		return found
	}
	// A file system that cannot make the socket private leaves an open one behind, and only a valid pointer may replace it.
	var open *Unsafe
	if direct := filepath.Join(dir, server.ControlSocket); fsLexists(direct) {
		found := node(direct, fs.ModeSocket, otherAccounts, privateFile)
		if found == nil || found.Reason != reasonMode {
			return found
		}
		open = found
	}
	pointer := filepath.Join(dir, server.ControlPointer)
	if !fsLexists(pointer) {
		return open
	}
	if found := node(pointer, 0, otherAccounts, privateFile); found != nil {
		return found
	}
	data, found := readPointer(pointer)
	if found != nil {
		return found
	}
	target := strings.TrimSpace(string(data))
	if !filepath.IsAbs(target) || filepath.Base(target) != server.FallbackSocket ||
		filepath.Base(filepath.Dir(target)) != server.FallbackPrefix+server.Folder(dir) {
		return &Unsafe{Reason: reasonPointer, Detail: pointer + " does not point to this settings folder's control socket.",
			Fix: "Remove it and restart the icebath server."}
	}
	if !fsLexists(target) {
		return open
	}
	if found := node(filepath.Dir(target), fs.ModeDir, otherAccounts, privateFolder); found != nil {
		return found
	}
	return node(target, fs.ModeSocket, otherAccounts, privateFile)
}

// folder checks the settings folder itself: a folder this account owns. It keeps the mode its owner chose, but no other account may
// write it and swap the socket, which a user private group with group write does not allow.
func folder(dir string) *Unsafe {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil
	}
	if found := node(dir, fs.ModeDir, 0, ""); found != nil {
		return found
	}
	if server.FolderShared(dir, info) {
		return &Unsafe{Reason: reasonMode, Detail: fmt.Sprintf("%s has mode %04o, which lets another account write it.", dir,
			info.Mode().Perm()), Fix: "Run chmod go-w " + quote(dir) + "."}
	}
	return nil
}

// readPointer reads the pointer file without following a link and without waiting on a pipe put in its place, and checks the file it
// opened is still a private regular file that this account owns.
func readPointer(pointer string) ([]byte, *Unsafe) {
	unsafe := &Unsafe{Reason: reasonPointer, Detail: pointer + " does not point to this settings folder's control socket.",
		Fix: "Remove it and restart the icebath server."}
	fd, err := syscall.Open(pointer, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, unsafe
	}
	file := os.NewFile(uintptr(fd), pointer)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&otherAccounts != 0 {
		return nil, unsafe
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
		return nil, unsafe
	}
	data, err := io.ReadAll(io.LimitReader(file, pointerLongest+1))
	switch {
	case err != nil:
		return nil, unsafe
	case len(data) > pointerLongest:
		return nil, &Unsafe{Reason: reasonPointer, Detail: pointer + " is too large to point to a socket.",
			Fix: "Remove it and restart the icebath server."}
	}
	return data, nil
}

// fsLexists reports whether path names anything, without following a link.
func fsLexists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// node checks one node in the control channel: it has the kind given (a regular file for zero), this account owns it, and none of the
// forbidden permission bits are set. chmod is the mode argument that repairs the permissions. A node that does not exist is fine.
func node(path string, kind, forbidden fs.FileMode, chmod string) *Unsafe {
	info, err := os.Lstat(path)
	if err != nil {
		return nil
	}
	if kind == 0 && !info.Mode().IsRegular() || kind != 0 && info.Mode()&kind == 0 {
		return &Unsafe{Reason: reasonPath, Detail: path + " is not the kind of file the control channel uses (" + info.Mode().String() + ").",
			Fix: "Move it away and restart the icebath server."}
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return &Unsafe{Reason: reasonPath, Detail: fmt.Sprintf("%s belongs to user %d, and this account is user %d.", path, stat.Uid,
			os.Getuid()), Fix: "Give it to your account with chown."}
	}
	if info.Mode().Perm()&forbidden != 0 {
		return &Unsafe{Reason: reasonMode, Detail: fmt.Sprintf("%s has mode %04o, which lets another account use it.", path,
			info.Mode().Perm()), Fix: "Run chmod " + chmod + " " + quote(path) + "."}
	}
	return nil
}

// quote writes path as one word in a shell command.
func quote(path string) string {
	if !strings.ContainsAny(path, " \t\n'\"\\$`!*?[]{}()<>|&;~#") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
