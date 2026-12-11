//go:build unix

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// socketPathMost is the longest socket path used: sun_path holds 104 bytes on macOS and BSD and 108 on Linux, less the NUL.
const socketPathMost = 100

// bindWait bounds how long a process waits for another one that is binding the same control socket at that moment.
const bindWait = 2 * time.Second

// listenControl binds the settings folder's control socket and serves each connection with serve until ctx ends or the returned
// function runs. Only a peer running as this account is verified, and only while the settings folder is private to it. When serve
// reports release, the channel closes before that connection does.
func listenControl(ctx context.Context, dir string, serve func(io.ReadWriter, func(time.Time), func() Peer) bool) (func(), error) {
	shared := networked(dir)
	path, pointer, err := controlBind(dir, shared)
	if err != nil {
		return nil, err
	}
	listener, bound, err := bindControl(ctx, path)
	if err != nil {
		return nil, err
	}
	release := func() {
		listener.Close()
		if now, err := os.Lstat(path); err == nil && os.SameFile(now, bound) {
			os.Remove(path)
		}
	}
	if pointer != "" {
		if err := fsx.Write(pointer, []byte(path), 0o600); err != nil {
			release()
			return nil, err
		}
	}
	stop := sync.OnceFunc(func() {
		release()
		// On a network file system every computer that shares the folder names the same socket path of its own in the pointer, so the
		// pointer stays for the others; a socket nobody serves at that path reads as absent.
		if pointer == "" || shared {
			return
		}
		if named, err := os.ReadFile(pointer); err == nil && strings.TrimSpace(string(named)) == path {
			os.Remove(pointer)
		}
		// Remove the fallback folders once empty. A folder a newer server still uses keeps its socket and stays.
		folder := filepath.Dir(path)
		if os.Remove(folder) == nil {
			if parent := filepath.Dir(folder); strings.HasPrefix(filepath.Base(parent), FallbackPrefix) {
				os.Remove(parent)
			}
		}
	})
	context.AfterFunc(ctx, stop)
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
					return
				}
				// Back off briefly on accept failures such as running out of descriptors.
				select {
				case <-ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
				continue
			}
			go func() {
				released := serve(conn, func(at time.Time) { conn.SetDeadline(at) }, func() Peer {
					// The folder is checked for each peer, so a folder that turned reachable by other accounts stops minting at once.
					uid, ok := peerUID(conn)
					if !ok || uid != os.Getuid() || !private(dir) {
						return Peer{}
					}
					pid, _ := peerPID(conn)
					return Peer{Subject: "uid:" + strconv.Itoa(uid), PID: pid}
				})
				if released {
					stop()
				}
				conn.Close()
			}()
		}
	}()
	return stop, nil
}

// bindControl binds the control socket at path, private to this account, unless a process listens there already. Two processes that
// find the same stale socket at once would each remove it and bind, the second unlinking the first one's live socket, so the socket's
// lock file is held from the look at the old socket until the new one is bound. It returns the listener and the node it bound.
func bindControl(ctx context.Context, path string) (*net.UnixListener, fs.FileInfo, error) {
	unlock, err := fsx.Lock(ctx, path+".lock", bindWait)
	if err != nil {
		return nil, nil, fmt.Errorf("Another process is opening this settings folder's control channel right now: %w", err)
	}
	defer unlock()
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		conn.Close()
		return nil, nil, ErrControlConflict
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSocket != 0 {
		os.Remove(path)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	// The socket is unlinked only while it is still this listener's own, so stopping never removes a newer server's socket.
	listener.SetUnlinkOnClose(false)
	bound, err := os.Lstat(path)
	if err != nil {
		listener.Close()
		return nil, nil, err
	}
	fail := func(err error) (*net.UnixListener, fs.FileInfo, error) {
		listener.Close()
		if now, statErr := os.Lstat(path); statErr == nil && os.SameFile(now, bound) {
			os.Remove(path)
		}
		return nil, nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fail(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Perm()&0o077 != 0 {
		return fail(errors.New("The control socket stays reachable by other accounts on this file system, so it was not opened."))
	}
	return listener, bound, nil
}

// networked reports whether the settings folder dir lies on a network file system, which other computers may share. A socket node there
// is reachable only from the computer that made it, and from every other computer it looks like a stale one that is safe to replace, so
// the control channel of such a folder lives in a private folder of each computer instead, and reaches only that computer's terminals.
func networked(dir string) bool {
	return slices.Contains(fsx.NetworkKinds, fsx.MountKind(dir))
}

// dialControl sends line to the settings folder's control socket and returns the response line. With released set it then waits, within
// ctx, for the server to close the connection.
func dialControl(ctx context.Context, dir string, line []byte, released bool) ([]byte, error) {
	path, ok := controlTarget(dir)
	if !ok {
		return nil, ErrControlAbsent
	}
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "unix", path)
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return nil, ErrControlAbsent
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return nil, ErrControlInaccessible
	case err != nil:
		return nil, err
	}
	conn := raw.(*net.UnixConn)
	defer conn.Close()
	if uid, ok := peerUID(conn); ok && uid != os.Getuid() {
		return nil, ErrControlInaccessible
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()
	if _, err := conn.Write(line); err != nil {
		return nil, err
	}
	reply, err := readLine(conn, controlResponseMost)
	if err != nil || !released {
		return reply, err
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(conn, controlResponseMost)); err != nil {
		return nil, err
	}
	return reply, nil
}

// controlTarget returns the socket a client dials for dir: the folder's own socket, else the private pointer's fallback target. A
// folder on a network file system is only ever served through the pointer, which names a socket of this computer.
func controlTarget(dir string) (string, bool) {
	direct := controlPath(dir)
	if info, err := os.Lstat(direct); err == nil && info.Mode()&fs.ModeSocket != 0 && !networked(dir) {
		return direct, true
	}
	pointer := controlPointer(dir)
	info, err := os.Lstat(pointer)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedHere(info) {
		return "", false
	}
	data, err := os.ReadFile(pointer)
	target := strings.TrimSpace(string(data))
	if err != nil || target == "" || !filepath.IsAbs(target) {
		return "", false
	}
	if info, err := os.Lstat(target); err != nil || info.Mode()&fs.ModeSocket == 0 {
		return "", false
	}
	return target, true
}

// controlBind returns the socket path to bind for dir, and the pointer file to publish when the folder's own path is too long or the
// folder is shared over a network file system.
func controlBind(dir string, shared bool) (string, string, error) {
	if direct := controlPath(dir); len(direct) <= socketPathMost && !shared {
		return direct, "", nil
	}
	name := FallbackPrefix + controlName(dir)
	var roots []string
	if runtime := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(runtime) && private(runtime) {
		roots = append(roots, runtime)
	}
	roots = append(roots, os.TempDir(), "/tmp")
	for _, root := range roots {
		path := filepath.Join(root, name, FallbackSocket)
		if len(path) > socketPathMost {
			continue
		}
		folder := filepath.Dir(path)
		if err := os.Mkdir(folder, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			continue
		}
		if info, err := os.Lstat(folder); err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0 && ownedHere(info) {
			return path, controlPointer(dir), nil
		}
		// Another account squatted the predictable name, so bind under a fresh folder nobody can predict.
		fresh, err := os.MkdirTemp(root, FallbackPrefix)
		if err != nil {
			continue
		}
		path = filepath.Join(fresh, name, FallbackSocket)
		if len(path) > socketPathMost || os.Mkdir(filepath.Dir(path), 0o700) != nil {
			os.RemoveAll(fresh)
			continue
		}
		return path, controlPointer(dir), nil
	}
	return "", "", errors.New("No private folder has a path short enough for the control socket. Use a shorter settings folder path.")
}

// private reports whether path is a folder owned by this account that other accounts cannot write.
func private(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && ownedHere(info) && !FolderShared(path, info)
}

// ownedHere reports whether this account owns the file.
func ownedHere(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid()
}
