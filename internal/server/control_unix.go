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

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// socketPathMost is the longest socket path used: sun_path holds 104 bytes on macOS and BSD and 108 on Linux, less the NUL.
const socketPathMost = 100

// bindWait bounds how long a process waits for another one that is binding the same control socket at that moment.
const bindWait = 2 * time.Second

// Names in a fallback folder besides its socket: the lock file that serializes binding the socket, the lock the process that serves the
// socket holds for as long as its control channel stays open, and the file that names the settings folder the socket serves.
const (
	fallbackBinding  = FallbackSocket + ".lock"
	fallbackOwner    = "owner.lock"
	fallbackSettings = "settings"
)

// fallbackNames are every name a fallback folder holds.
var fallbackNames = []string{FallbackSocket, fallbackBinding, fallbackOwner, fallbackSettings}

// sweeping makes the first control channel a process opens sweep the fallback folders that processes which ended left behind.
var sweeping sync.Once

// listenControl binds the settings folder's control socket and serves each connection with serve until ctx ends or the returned
// function runs. Only a peer running as this account is verified, and only while the settings folder is private to it. When serve
// reports release, the channel closes before that connection does. The first call of a process removes the fallback folders that
// processes which ended left behind (sweepFallbacks). Every way out removes what the call made: a start that fails, and the returned
// function, which also runs when ctx ends.
func listenControl(ctx context.Context, dir string, serve func(io.ReadWriter, func(time.Time), func() Peer) bool) (func(), error) {
	sweeping.Do(func() { sweepFallbacks(fallbackRoots()...) })
	shared := networked(dir)
	path, pointer, claim, err := controlBind(ctx, dir, shared)
	if err != nil {
		return nil, err
	}
	listener, bound, err := bindControl(ctx, path)
	if err != nil {
		claim.letGo()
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
			claim.letGo()
			return nil, err
		}
	}
	stop := sync.OnceFunc(func() {
		release()
		// On a network file system every computer that shares the folder names the same socket path of its own in the pointer, so the
		// pointer stays for the others. A socket nobody serves at that path reads as absent. The fallback folder is this computer's own
		// either way, so it goes.
		if pointer != "" && !shared {
			if named, err := os.ReadFile(pointer); err == nil && strings.TrimSpace(string(named)) == path {
				os.Remove(pointer)
			}
		}
		// The socket in the settings folder itself leaves its lock file there, which the next start of the folder's server takes again.
		claim.letGo()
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
// folder is shared over a network file system. A socket in a fallback folder comes with the claim this process holds on that folder,
// which removes the folder when it lets go of it, and nil when another living process holds the folder: binding its socket finds out
// whether that process serves it.
func controlBind(ctx context.Context, dir string, shared bool) (string, string, *fallback, error) {
	if direct := controlPath(dir); len(direct) <= socketPathMost && !shared {
		return direct, "", nil, nil
	}
	name := FallbackPrefix + controlName(dir)
	for _, root := range fallbackRoots() {
		path := filepath.Join(root, name, FallbackSocket)
		if len(path) > socketPathMost {
			continue
		}
		folder := filepath.Dir(path)
		if err := os.Mkdir(folder, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			continue
		}
		claim := claimFallback(ctx, folder, "", dir)
		info, err := os.Lstat(folder)
		if err == nil && claim != nil && info.IsDir() && ownedHere(info) && info.Mode().Perm()&0o077 != 0 && info.Mode().Perm()&0o022 == 0 {
			// The server that handed the folder over removed it while this one waited for its lock, and taking the lock made it again with
			// the default mode, which no other account can write: it is made private before it is used.
			if os.Chmod(folder, 0o700) == nil {
				info, err = os.Lstat(folder)
			}
		}
		if err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0 && ownedHere(info) {
			return path, controlPointer(dir), claim, nil
		}
		claim.letGo()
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
		return path, controlPointer(dir), claimFallback(ctx, filepath.Dir(path), fresh, dir), nil
	}
	return "", "", nil, errors.New("No private folder has a path short enough for the control socket. Use a shorter settings folder path.")
}

// fallbackRoots returns the folders a fallback folder is made in, in the order they are tried: the private runtime folder
// XDG_RUNTIME_DIR names, the temporary folder, and /tmp.
func fallbackRoots() []string {
	var roots []string
	if runtime := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(runtime) && private(runtime) {
		roots = append(roots, runtime)
	}
	for _, root := range []string{os.TempDir(), "/tmp"} {
		if !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	return roots
}

// fallback is a fallback folder this process holds for its control channel: its owner lock, held until letGo, and the folder
// MkdirTemp made around it, empty for none.
type fallback struct {
	folder, container string
	unlock            func()
	once              sync.Once
}

// claimFallback takes the owner lock of folder, the fallback folder of the settings folder dir, and records dir in it, so a later start
// of any icebath server tells the folder from one that a process which ended left behind (sweepFallbacks). container is the folder
// MkdirTemp made around folder, empty for none. It returns nil at once when a process that holds the lock answers on the folder's
// socket, and when the lock is not had within bindWait: another living process holds the folder, and binding the socket says so. A
// holder that does not answer yet is a server that is starting or a sweep that looks at the folder, which the wait outlasts.
func claimFallback(ctx context.Context, folder, container, dir string) *fallback {
	owner := filepath.Join(folder, fallbackOwner)
	unlock, held, err := fsx.TryLock(owner)
	if err == nil && !held && !answers(filepath.Join(folder, FallbackSocket)) {
		unlock, err = fsx.Lock(ctx, owner, bindWait)
		held = err == nil
	}
	if err != nil || !held {
		return nil
	}
	// Without the record a later sweep still removes the folder once this process ends, and leaves the pointer to the system's checks.
	if err := os.WriteFile(filepath.Join(folder, fallbackSettings), []byte(dir), 0o600); err != nil {
		log.Debug().Err(err).Str("folder", folder).Msg("The fallback folder of the control channel does not name its settings folder")
	}
	return &fallback{folder: folder, container: container, unlock: unlock}
}

// letGo removes what this process made for its fallback socket once the socket is gone or was never bound: the record, the lock files,
// the folder and the folder MkdirTemp made around it. A socket another process bound in the folder keeps the folder. Everything is
// removed while the owner lock is held, so no other process removes or claims the folder meanwhile, and a process that waits for the
// lock takes a new one (fsx checks that the path still names the file it locked). A nil fallback lets nothing go.
func (f *fallback) letGo() {
	if f == nil {
		return
	}
	f.once.Do(func() {
		os.Remove(filepath.Join(f.folder, fallbackSettings))
		unbound(filepath.Join(f.folder, FallbackSocket))
		os.Remove(filepath.Join(f.folder, fallbackOwner))
		f.unlock()
		if os.Remove(f.folder) == nil && f.container != "" {
			os.Remove(f.container)
		}
	})
}

// unbound removes the lock file that serializes binding the socket at path, in a folder this process holds, once no socket is bound
// there. It holds that lock while it removes the file, so a process about to bind takes a new lock file.
func unbound(path string) {
	unlock, held, err := fsx.TryLock(path + ".lock")
	if err != nil || !held {
		return
	}
	defer unlock()
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		os.Remove(path + ".lock")
	}
}

// sweepFallbacks removes from each of roots the fallback folders no living process serves, and the fallback folders MkdirTemp made
// around them. A fallback folder goes when this account owns it, it holds nothing a fallback folder never holds, nobody holds its owner
// lock, which the system releases when the process that held it ends however it ends, nobody binds its socket at that moment, and nobody
// answers on its socket, which an icebath from before owner locks would. The pointer file of the settings folder the folder served goes
// with it when it still names that folder's socket and the settings folder is not shared over a network file system. Whether the
// settings folder still exists does not matter: a process that serves it holds the lock.
func sweepFallbacks(roots ...string) {
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			rest, ok := strings.CutPrefix(entry.Name(), FallbackPrefix)
			if !ok || !entry.IsDir() {
				continue
			}
			switch folder := filepath.Join(root, entry.Name()); {
			case fallbackNamed(rest):
				sweepFallback(folder)
			case madeTemp(rest):
				sweepContainer(folder)
			}
		}
	}
}

// fallbackNamed reports whether rest, a folder name after FallbackPrefix, is a settings folder's control name (controlName).
func fallbackNamed(rest string) bool {
	return len(rest) == 16 && strings.Trim(rest, "0123456789abcdef") == ""
}

// madeTemp reports whether rest, a folder name after FallbackPrefix, is the random number os.MkdirTemp adds, at most ten digits.
func madeTemp(rest string) bool {
	return rest != "" && len(rest) <= 10 && strings.Trim(rest, "0123456789") == ""
}

// sweepContainer sweeps the fallback folders in folder, which MkdirTemp made for a predictable name another account had taken, and
// removes folder once it is empty. A folder holding anything else is left as it is.
func sweepContainer(folder string) {
	if !ours(folder) {
		return
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if rest, ok := strings.CutPrefix(entry.Name(), FallbackPrefix); !ok || !entry.IsDir() || !fallbackNamed(rest) {
			return
		}
	}
	for _, entry := range entries {
		sweepFallback(filepath.Join(folder, entry.Name()))
	}
	os.Remove(folder)
}

// sweepFallback removes folder, a fallback folder, when no living process serves it (sweepFallbacks).
func sweepFallback(folder string) {
	if !ours(folder) {
		return
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !slices.Contains(fallbackNames, entry.Name()) {
			return
		}
	}
	owned, held, err := fsx.TryLock(filepath.Join(folder, fallbackOwner))
	if err != nil || !held {
		return
	}
	defer owned()
	socket := filepath.Join(folder, FallbackSocket)
	binding, held, err := fsx.TryLock(socket + ".lock")
	if err != nil || !held {
		return
	}
	defer binding()
	if answers(socket) {
		return
	}
	if named, err := os.ReadFile(filepath.Join(folder, fallbackSettings)); err == nil {
		unpoint(strings.TrimSpace(string(named)), socket)
	}
	for _, name := range fallbackNames {
		os.Remove(filepath.Join(folder, name))
	}
	os.Remove(folder)
}

// answers reports whether a process listens on the socket at path. No socket, and a socket that refuses, answer nothing.
func answers(path string) bool {
	if info, err := os.Lstat(path); err != nil || info.Mode()&fs.ModeSocket == 0 {
		return false
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.ENOENT)
	}
	conn.Close()
	return true
}

// unpoint removes the pointer file of the settings folder dir when it names socket, a fallback socket nobody serves any more. The
// pointer of a folder shared over a network file system stays, since every computer that shares the folder names the same path in it.
func unpoint(dir, socket string) {
	if !filepath.IsAbs(dir) || networked(dir) {
		return
	}
	pointer := controlPointer(dir)
	if info, err := os.Lstat(pointer); err != nil || !info.Mode().IsRegular() || !ownedHere(info) {
		return
	}
	if named, err := os.ReadFile(pointer); err == nil && strings.TrimSpace(string(named)) == socket {
		os.Remove(pointer)
	}
}

// ours reports whether path is a folder, not a link to one, that this account owns.
func ours(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && ownedHere(info)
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
