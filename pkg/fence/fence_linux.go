//go:build linux

package fence

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

// Landlock filesystem rights denied everywhere outside granted rules: file writes and directory mutations.
const (
	treeRights = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_REFER
	// Lowest Landlock ABI version supporting cross-directory renames (REFER). ABI v1 denies all cross-directory renames.
	landlockLeast = 2
	// Landlock ABI version that adds file truncation control.
	landlockTruncates = 3
)

// holdsAll is false because Linux isolation confines only the commands started through Start, never this process.
const holdsAll = false

// bindScript runs inside the mount namespace as namespace root to reconcile mounts:
// "ro" bind-mounts a path read-only, "rw" bind-mounts an ancestor folder so it cannot be renamed or removed,
// and "off"/"offall" lazily detach those mounts so open file descriptors or child working directories do not stall updates on EBUSY.
const bindScript = `mount=$1 umount=$2 findmnt=$3; shift 3
rc=0
while [ $# -gt 1 ]; do
	op=$1 path=$2; shift 2
	case $op in
	ro) "$findmnt" -M "$path" -O ro >/dev/null 2>&1 ||
		{ "$mount" --bind "$path" "$path" && { "$mount" -o remount,bind,ro "$path" || { "$umount" -l "$path"; false; }; }; } || rc=1 ;;
	rw) "$findmnt" -M "$path" >/dev/null 2>&1 || "$mount" --rbind "$path" "$path" || rc=1 ;;
	off) "$umount" -l "$path" 2>/dev/null ;;
	offall) "$umount" -R -l "$path" 2>/dev/null ;;
	esac
done
exit $rc`

// enterScript runs after entering the mount namespace and nested unprivileged user namespace.
// It re-enters the working directory by path (escaping the host cwd mount), restores any deferred
// dynamic-linker or shell-startup environment variables without defining extra shell variables,
// and execs the target binary directly.
const enterScript = `cd -- "$1" || exit 126
shift
while [ "$1" != "--" ]; do
	eval "export ${1%%=*}=\"\${1#*=}\""
	shift
done
shift
exec -- "$@"`

// host tracks the selected Linux isolation mechanism and its active state.
var host struct {
	// Guards mechanism selection, namespace mount updates, and Landlock lane starts.
	sync.Mutex
	picked bool
	mode   Mode
	why    string
	space  *space
	// Landlock ABI version reported by the kernel, or 0 when unavailable.
	version int
	lane    *lane
}

// space holds open descriptors to a persistent user+mount namespace pair along with helper tool paths.
type space struct {
	unshare, nsenter, mount, umount, findmnt, sh string
	user, mnt                                    *os.File
	// Active mounts created in the namespace, keyed by path.
	bound map[string]binding
	fault string
}

// binding records one bind mount inside the namespace and its target inode.
type binding struct {
	ro       bool
	dev, ino uint64
}

// pinnedChild identifies a Pdeathsig child when pidfd_open is unavailable.
type pinnedChild struct {
	pid   int
	start int64
}

// lane runs a single OS thread confined by a Landlock ruleset so children inherit the restriction.
// The thread stays alive while active or while any Pdeathsig child it started is still running,
// then exits cleanly once retired and all pinned children terminate, or once the protection ends.
type lane struct {
	work chan func()
	// Closed right before the locked OS thread goroutine returns.
	done  chan struct{}
	paths []string
	// Ancestor directory metadata at ruleset creation time. Changes trigger a fresh lane for new siblings.
	marks map[string]mark
	// Process descriptors and fallback PIDs for Pdeathsig children, accessed only on the lane goroutine.
	pidfds []int
	pids   []pinnedChild
	// Closed when the protection ends, so the lane stops waiting for its pinned children
	halted chan struct{}
	// Read end of a pipe polled beside the pinned children's descriptors, which reports a hang-up once the protection ends
	wake int
	// Write end of that pipe, closed when the protection ends, or -1 once closed
	ring int
}

// lanes tracks every lane with a goroutine still running, so the end of the protection reaches the lanes already retired too.
var lanes struct {
	sync.Mutex
	live map[*lane]struct{}
}

// mark detects directory entry changes on an ancestor directory.
type mark struct {
	ino   uint64
	mtime int64
	nlink uint64
}

// pick probes and selects the best working Linux mechanism once on a scratch directory.
// It prefers a persistent mount namespace (protects only kept paths) and falls back to Landlock.
func pick() {
	if host.picked {
		return
	}
	host.picked = true
	if runtime.GOOS == "android" {
		host.why = "Android does not allow apps to enforce filesystem locks on child commands."
		return
	}
	scratch, err := os.MkdirTemp("", "icebath-fence-")
	if err != nil {
		host.why = "Could not create a scratch folder to verify filesystem isolation: " + err.Error() + "."
		return
	}
	defer os.RemoveAll(scratch)
	keep := filepath.Join(scratch, "kept")
	if real, err := filepath.EvalSymlinks(scratch); err == nil {
		scratch, keep = real, filepath.Join(real, "kept")
	}
	err = os.Mkdir(keep, 0o700)
	for _, file := range []string{filepath.Join(keep, "file"), filepath.Join(scratch, "free")} {
		if err == nil {
			err = os.WriteFile(file, nil, 0o600)
		}
	}
	if err != nil {
		host.why = "Could not populate a scratch folder to verify filesystem isolation: " + err.Error() + "."
		return
	}
	sp, err := newSpace()
	if err == nil {
		sp.settle([]string{keep})
		if err = faulted(sp.fault, proven(scratch, sp.start)); err == nil {
			sp.settle(nil)
			host.mode, host.space = Namespace, sp
			return
		}
		sp.settle(nil)
		sp.close()
	}
	host.why = "Read-only mounts for child commands could not be set up (" + err.Error() + ")"
	host.version = landlockVersion()
	if host.version < landlockLeast {
		host.why += ", and this kernel does not support Landlock ABI v2 or newer."
		return
	}
	l, err := openLane([]string{keep}, host.version)
	if err == nil {
		err = proven(scratch, l.start)
		l.retire()
	}
	if err != nil {
		host.why += ", and Landlock could not be applied (" + err.Error() + ")."
		return
	}
	host.mode = Landlock
	host.why += ", so Landlock is used instead, which also prevents commands from adding, removing, or renaming entries in parent folders."
}

// faulted returns an error for fault when non-empty, otherwise err.
func faulted(fault string, err error) error {
	if fault != "" {
		return errors.New(fault)
	}
	return err
}

// newSpace creates a user namespace (mapping this user to namespace root) and a slave mount namespace,
// keeping open file descriptors to both after the bootstrap holder exits.
func newSpace() (*space, error) {
	s := &space{bound: map[string]binding{}}
	for name, into := range map[string]*string{"unshare": &s.unshare, "nsenter": &s.nsenter, "mount": &s.mount, "umount": &s.umount,
		"findmnt": &s.findmnt, "sh": &s.sh} {
		path, err := exec.LookPath(name)
		if err != nil {
			return nil, fmt.Errorf("%s is not installed", name)
		}
		*into = path
	}
	holder := exec.Command(s.unshare, "--user", "--map-root-user", "--mount", "--propagation", "slave", "--", s.sh, "-c", "echo ok; read x")
	holder.Env, _ = splitEnv(os.Environ())
	in, err := holder.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := holder.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var said bytes.Buffer
	holder.Stderr = &said
	if err := holder.Start(); err != nil {
		return nil, err
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if strings.TrimSpace(line) == "ok" {
		at := "/proc/" + strconv.Itoa(holder.Process.Pid) + "/ns/"
		if s.user, err = os.Open(at + "user"); err == nil {
			s.mnt, err = os.Open(at + "mnt")
		}
	} else {
		err = errors.New(cmpText(strings.TrimSpace(said.String()), "could not create a user namespace"))
	}
	in.Close()
	holder.Wait()
	if err == nil {
		mine, _ := os.Readlink("/proc/self/ns/user")
		if made, linkErr := os.Readlink(s.ref(s.user)); linkErr != nil || made == mine {
			err = errors.New("could not create a user namespace")
		}
	}
	if err != nil {
		s.close()
		return nil, err
	}
	s.lend(sshIncluded())
	return s, nil
}

// lendScript copies root-owned files into a tmpfs owned by namespace root and bind-mounts them back
// over the original paths inside the namespace.
const lendScript = `mount=$1 umount=$2 at=$3; shift 3
"$mount" -t tmpfs -o mode=0755 tmpfs "$at" || exit 0
n=0
for file in "$@"; do
	n=$((n+1))
	cp "$file" "$at/$n" && chmod 0644 "$at/$n" && "$mount" --bind "$at/$n" "$file"
done
"$umount" -l "$at"
exit 0`

// lend bind-mounts copies of root-owned files owned by this user inside the namespace so tools like ssh
// do not reject them as owned by unmapped "nobody".
func (s *space) lend(files []string) {
	if len(files) == 0 {
		return
	}
	at, err := os.MkdirTemp("", "icebath-fence-")
	if err != nil {
		return
	}
	defer os.Remove(at)
	argv := s.entered(append([]string{s.sh, "-c", lendScript, "sh", s.mount, s.umount, at}, files...)...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, _ = splitEnv(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Debug().Err(err).Str("output", string(out)).Msg("fence: could not bind-mount root-owned ssh config files into namespace")
	}
}

// sshIncluded discovers files included from /etc/ssh/ssh_config that are owned by another UID.
// OpenSSH rejects included config files owned by unmapped UIDs ("nobody") inside a user namespace.
func sshIncluded() []string {
	const top = "/etc/ssh/ssh_config"
	var out []string
	seen := map[string]bool{}
	var read func(path string, depth int)
	read = func(path string, depth int) {
		data, err := os.ReadFile(path)
		if err != nil || depth > 16 {
			return
		}
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == '=' || r == '\r' })
			if len(fields) < 2 || !strings.EqualFold(fields[0], "include") {
				continue
			}
			for _, pattern := range fields[1:] {
				pattern = strings.Trim(pattern, `"`)
				if strings.HasPrefix(pattern, "~") {
					continue
				}
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(filepath.Dir(top), pattern)
				}
				matches, _ := filepath.Glob(pattern)
				for _, match := range matches {
					real, err := filepath.EvalSymlinks(match)
					if err != nil || seen[real] {
						continue
					}
					seen[real] = true
					var st unix.Stat_t
					if unix.Stat(real, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
						continue
					}
					if int(st.Uid) != os.Getuid() {
						out = append(out, real)
					}
					read(real, depth+1)
				}
			}
		}
	}
	read(top, 0)
	return out
}

// cmpText returns the first line of text, or fallback when empty.
func cmpText(text, fallback string) string {
	if line, _, _ := strings.Cut(text, "\n"); line != "" {
		return line
	}
	return fallback
}

// close releases the open namespace file descriptors.
func (s *space) close() {
	if s.user != nil {
		s.user.Close()
	}
	if s.mnt != nil {
		s.mnt.Close()
	}
}

// ref returns the /proc/<pid>/fd/<fd> path pointing to the open namespace descriptor f.
func (s *space) ref(f *os.File) string {
	return "/proc/" + strconv.Itoa(os.Getpid()) + "/fd/" + strconv.Itoa(int(f.Fd()))
}

// entered wraps argv with nsenter to enter the namespace as namespace root.
func (s *space) entered(argv ...string) []string {
	return append([]string{s.nsenter, "--user=" + s.ref(s.user), "--mount=" + s.ref(s.mnt), "--preserve-credentials", "--"}, argv...)
}

// settle reconciles the mounts inside the namespace with paths. Each existing kept path becomes a
// read-only self-bind mount, and each renameable ancestor directory becomes a writable self-bind mount
// so the path to a kept entry cannot be swapped out. Replaced inodes are automatically re-mounted.
func (s *space) settle(paths []string) {
	want := map[string]bool{}
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			want[p] = true
		}
	}
	for _, p := range paths {
		for dir := filepath.Dir(p); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
			if _, taken := want[dir]; taken || unix.Access(filepath.Dir(dir), unix.W_OK) != nil {
				continue
			}
			// Skip missing ancestors because there is no mount target yet.
			if st, err := os.Lstat(dir); err == nil && st.IsDir() {
				want[dir] = false
			}
		}
	}
	var ops, made []string
	for _, p := range slices.Backward(slices.Sorted(maps.Keys(s.bound))) {
		b, ok := s.bound[p]
		if !ok {
			continue
		}
		if ro, still := want[p]; still && ro == b.ro {
			continue
		}
		op := "offall"
		if b.ro {
			op = "off"
		}
		ops = append(ops, op, p)
		// Both lazy umount (off) and recursive lazy umount (offall) detach any nested mounts under p.
		// Dropping every descendant from s.bound ensures the mount pass below re-applies nested paths still in want.
		for k := range s.bound {
			if within(k, p) {
				delete(s.bound, k)
			}
		}
	}
	for _, p := range slices.Sorted(maps.Keys(want)) {
		var st unix.Stat_t
		if unix.Lstat(p, &st) != nil {
			continue
		}
		b := binding{ro: want[p], dev: uint64(st.Dev), ino: st.Ino}
		if s.bound[p] == b {
			continue
		}
		op := "rw"
		if b.ro {
			op = "ro"
		}
		ops, made = append(ops, op, p), append(made, p)
		s.bound[p] = b
	}
	if len(ops) == 0 {
		return
	}
	argv := s.entered(append([]string{s.sh, "-c", bindScript, "sh", s.mount, s.umount, s.findmnt}, ops...)...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, _ = splitEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err == nil {
		s.fault = ""
		return
	}
	// Retry failed mounts on the next settle.
	for _, p := range made {
		delete(s.bound, p)
	}
	fault := "Some folders could not be mounted read-only for child commands: " + cmpText(strings.TrimSpace(string(out)), err.Error()) + "."
	if fault != s.fault {
		log.Error().Err(err).Str("output", string(out)).Msg("fence: failed to reconcile mounts in command namespace")
	}
	s.fault = fault
}

// splitEnv separates dynamic-linker and shell-startup variables from env so nsenter, unshare, and sh
// never load untrusted shared objects or startup scripts while holding outer-userns CAP_SYS_ADMIN.
// Valid shell identifiers are returned in deferred so enterScript restores them right before execing
// the confined child binary. safe is always non-nil to preserve explicit empty environments.
func splitEnv(env []string) (safe, deferred []string) {
	safe = make([]string, 0, len(env))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			safe = append(safe, entry)
			continue
		}
		if strings.HasPrefix(key, "BASH_FUNC_") {
			continue
		}
		if isDeferredEnv(key) {
			if isShellIdent(key) {
				deferred = append(deferred, entry)
			}
			continue
		}
		safe = append(safe, entry)
	}
	return safe, deferred
}

// isDeferredEnv reports whether key affects the dynamic linker, glibc behavior, or POSIX sh startup
// and must be withheld from nsenter, unshare, and sh until the final confined exec.
func isDeferredEnv(key string) bool {
	if strings.HasPrefix(key, "LD_") {
		return true
	}
	switch key {
	case "GLIBC_TUNABLES", "GCONV_PATH", "GETCONF_DIR", "HOSTALIASES", "LOCALDOMAIN", "LOCPATH",
		"MALLOC_TRACE", "NIS_PATH", "NLSPATH", "RESOLV_HOST_CONF", "RES_OPTIONS",
		"ENV", "BASH_ENV", "CDPATH", "SHELLOPTS", "BASHOPTS", "FPATH", "ZDOTDIR", "GLOBIGNORE":
		return true
	}
	return false
}

// isShellIdent reports whether s is a valid POSIX shell variable name.
func isShellIdent(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		letter := b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b == '_'
		digit := b >= '0' && b <= '9'
		if i == 0 && !letter || !letter && !digit {
			return false
		}
	}
	return true
}

// start launches cmd inside the mount namespace and a nested unprivileged user namespace where it
// has no capability over the mounts. Commands that would fail to start outside are delegated directly
// to cmd.Start so callers get the expected error.
func (s *space) start(cmd *exec.Cmd) error {
	if cmd.Err != nil || cmd.Path == "" || len(cmd.Args) == 0 || cmd.Process != nil {
		return cmd.Start()
	}
	if attr := cmd.SysProcAttr; attr != nil && (attr.Cloneflags != 0 || attr.Unshareflags != 0 || attr.Credential != nil || attr.Chroot != "") {
		return cmd.Start()
	}
	dir := cmd.Dir
	if dir == "" {
		var err error
		if dir, err = os.Getwd(); err != nil {
			dir = "/"
		}
	} else if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	program := cmd.Path
	if !filepath.IsAbs(program) {
		program = filepath.Join(dir, program)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return cmd.Start()
	}
	if st, err := os.Stat(program); err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return cmd.Start()
	}
	origPath, origArgs, origEnv := cmd.Path, cmd.Args, cmd.Env
	baseEnv := origEnv
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	safeEnv, deferred := splitEnv(baseEnv)
	argv := s.entered(s.unshare, "--user", "--map-user="+strconv.Itoa(os.Getuid()), "--map-group="+strconv.Itoa(os.Getgid()), "--",
		s.sh, "-c", enterScript, "sh", dir)
	argv = append(argv, deferred...)
	argv = append(argv, "--", program)
	cmd.Path, cmd.Args, cmd.Env = s.nsenter, append(argv, origArgs[1:]...), safeEnv
	err := cmd.Start()
	cmd.Path, cmd.Args, cmd.Env = origPath, origArgs, origEnv
	return err
}

// landlockVersion returns the kernel Landlock ABI version, or 0 when unsupported or disabled.
func landlockVersion() int {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0
	}
	return int(v)
}

// openLane starts a locked OS thread under a Landlock ruleset protecting paths and returns once confined.
func openLane(paths []string, version int) (*lane, error) {
	var ends [2]int
	if err := unix.Pipe2(ends[:], unix.O_CLOEXEC); err != nil {
		return nil, err
	}
	l := &lane{work: make(chan func()), done: make(chan struct{}), halted: make(chan struct{}), wake: ends[0], ring: ends[1],
		paths: slices.Clone(paths), marks: map[string]mark{}}
	lanes.Lock()
	if lanes.live == nil {
		lanes.live = map[*lane]struct{}{}
	}
	lanes.live[l] = struct{}{}
	lanes.Unlock()
	ready := make(chan error, 1)
	life.work.Add(1)
	go func() {
		defer life.work.Done()
		defer close(l.done)
		defer l.leave()
		// Never unlocked: Landlock cannot be removed from a thread, so the Go runtime destroys the OS thread when this goroutine exits.
		runtime.LockOSThread()
		err := l.confine(version)
		ready <- err
		if err != nil {
			return
		}
		for job := range l.work {
			job()
		}
		l.waitPinned()
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return l, nil
}

// confine restricts the calling OS thread with a Landlock ruleset that denies writes everywhere and
// grants write access back to every sibling entry outside the kept paths and their ancestor directories.
// Landlock has no deny rules, so ancestor directories themselves remain without directory-mutation rights.
func (l *lane) confine(version int) error {
	handled, file := uint64(treeRights), uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE)
	if version >= landlockTruncates {
		handled |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
		file |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	attr := unix.LandlockRulesetAttr{Handled_access_fs: handled}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return errno
	}
	ruleset := int(fd)
	defer unix.Close(ruleset)
	keptPath, above := map[string]bool{}, map[string]bool{"/": true}
	for _, p := range l.paths {
		keptPath[p] = true
	}
	for _, p := range l.paths {
		for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
			above[dir] = true
			if dir == "/" || dir == "." {
				break
			}
		}
	}
	for dir := range above {
		if keptPath[dir] {
			continue
		}
		l.marks[dir] = markOf(dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			p := filepath.Join(dir, entry.Name())
			if above[p] || keptPath[p] {
				continue
			}
			grant(ruleset, p, handled, file)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return errno
	}
	return nil
}

// grant adds a Landlock path rule for path: full tree rights for directories, content-write rights
// for regular files, and no rule for symlinks (evaluated at their resolved target).
func grant(ruleset int, path string, tree, file uint64) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return
	}
	rule := unix.LandlockPathBeneathAttr{Parent_fd: int32(fd)}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return
	case unix.S_IFDIR:
		rule.Allowed_access = tree
	default:
		rule.Allowed_access = file
	}
	unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0)
}

// markOf returns the inode, mtime, and link-count snapshot of dir.
func markOf(dir string) mark {
	var st unix.Stat_t
	if unix.Stat(dir, &st) != nil {
		return mark{}
	}
	return mark{ino: st.Ino, mtime: st.Mtim.Nano(), nlink: uint64(st.Nlink)}
}

// fresh reports whether the lane still matches paths and no ancestor directory has changed entries.
func (l *lane) fresh(paths []string) bool {
	if !slices.Equal(l.paths, paths) {
		return false
	}
	for dir, m := range l.marks {
		if markOf(dir) != m {
			return false
		}
	}
	return true
}

// start launches cmd on the lane's confined OS thread and records any Pdeathsig child so retiring
// the lane keeps the thread alive until that child exits rather than killing it early or leaking forever.
func (l *lane) start(cmd *exec.Cmd) error {
	var err error
	done := make(chan struct{})
	l.work <- func() {
		l.prunePinned()
		err = cmd.Start()
		if err == nil && cmd.Process != nil && cmd.SysProcAttr != nil && cmd.SysProcAttr.Pdeathsig != 0 {
			l.pin(cmd.Process.Pid)
		}
		close(done)
	}
	<-done
	return err
}

// pin opens a pidfd for pid (falling back to /proc/<pid>/stat) on the lane goroutine.
func (l *lane) pin(pid int) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err == nil {
		l.pidfds = append(l.pidfds, fd)
		return
	}
	if errors.Is(err, unix.ESRCH) {
		return
	}
	if start, state, ok := procStat(pid); ok && state != "Z" && state != "X" {
		l.pids = append(l.pids, pinnedChild{pid: pid, start: start})
	}
}

// prunePinned closes pidfds and drops fallback records for Pdeathsig children that have already exited.
func (l *lane) prunePinned() {
	if len(l.pidfds) > 0 {
		fds := make([]unix.PollFd, len(l.pidfds))
		for i, fd := range l.pidfds {
			fds[i] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
		}
		if n, err := unix.Poll(fds, 0); err == nil && n > 0 {
			kept := l.pidfds[:0]
			for i, p := range fds {
				if p.Revents != 0 {
					unix.Close(l.pidfds[i])
				} else {
					kept = append(kept, l.pidfds[i])
				}
			}
			l.pidfds = kept
		}
	}
	if len(l.pids) > 0 {
		l.pids = slices.DeleteFunc(l.pids, func(c pinnedChild) bool { return !childAlive(c) })
	}
}

// waitPinned blocks the lane's OS thread until every Pdeathsig child it started has exited,
// preventing premature Pdeathsig delivery while avoiding permanent thread leaks. Once the protection
// ends it stops waiting, and the children still running get their Pdeathsig signal when the thread
// exits, the same signal this process exiting sends them.
func (l *lane) waitPinned() {
	for len(l.pidfds) > 0 {
		fds := make([]unix.PollFd, len(l.pidfds), len(l.pidfds)+1)
		for i, fd := range l.pidfds {
			fds[i] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
		}
		fds = append(fds, unix.PollFd{Fd: int32(l.wake), Events: unix.POLLIN})
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || fds[len(fds)-1].Revents != 0 {
			for _, fd := range l.pidfds {
				unix.Close(fd)
			}
			l.pidfds = nil
			if err == nil {
				l.pids = nil
			}
			break
		}
		kept := l.pidfds[:0]
		for i, fd := range l.pidfds {
			if fds[i].Revents != 0 {
				unix.Close(fd)
			} else {
				kept = append(kept, fd)
			}
		}
		l.pidfds = kept
	}
	for len(l.pids) > 0 {
		l.pids = slices.DeleteFunc(l.pids, func(c pinnedChild) bool { return !childAlive(c) })
		if len(l.pids) == 0 {
			break
		}
		select {
		case <-l.halted:
			l.pids = nil
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// leave unregisters the lane and closes its pipe as its goroutine returns.
func (l *lane) leave() {
	lanes.Lock()
	defer lanes.Unlock()
	delete(lanes.live, l)
	unix.Close(l.wake)
	if l.ring >= 0 {
		unix.Close(l.ring)
		l.ring = -1
	}
}

// stop makes the lane stop waiting for its pinned children once retired. Caller must hold lanes.Mutex.
func (l *lane) stop() {
	if l.ring < 0 {
		return
	}
	unix.Close(l.ring)
	l.ring = -1
	close(l.halted)
}

// childAlive reports whether the fallback-tracked Pdeathsig child is still running and non-zombie.
func childAlive(c pinnedChild) bool {
	start, state, ok := procStat(c.pid)
	return ok && state != "Z" && state != "X" && start == c.start
}

// procStat reads the start timestamp and single-letter state from /proc/<pid>/stat.
func procStat(pid int) (start int64, state string, ok bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, "", false
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return 0, "", false
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return 0, "", false
	}
	n, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return n, fields[0], true
}

// retire closes the lane so its locked OS thread exits as soon as any Pdeathsig children terminate.
func (l *lane) retire() {
	close(l.work)
}

// apply updates the active Linux mechanism for paths and reports whether running processes follow live. loose reports whether a
// command started outside every mechanism runs, which a namespace never reaches.
func apply(paths []string, loose bool) bool {
	host.Lock()
	defer host.Unlock()
	if len(paths) > 0 {
		pick()
	}
	switch host.mode {
	case Namespace:
		host.space.settle(paths)
		return !loose || len(paths) == 0
	case Landlock:
		if host.lane != nil {
			host.lane.retire()
			host.lane = nil
		}
		return false
	}
	return true
}

// start launches cmd under the selected mechanism, falling back to cmd.Start if setup fails.
func start(cmd *exec.Cmd, paths []string) error {
	host.Lock()
	pick()
	switch host.mode {
	case Namespace:
		host.space.settle(paths)
		sp := host.space
		host.Unlock()
		return sp.start(cmd)
	case Landlock:
		defer host.Unlock()
		// After the protection ended, a lane opened here would never retire, so the command starts without one.
		if life.over.Load() {
			return cmd.Start()
		}
		if host.lane != nil && !host.lane.fresh(paths) {
			host.lane.retire()
			host.lane = nil
		}
		if host.lane == nil {
			l, err := openLane(paths, host.version)
			if err != nil {
				log.Error().Err(err).Msg("fence: could not confine thread with Landlock, starting command without isolation")
				return cmd.Start()
			}
			host.lane = l
		}
		return host.lane.start(cmd)
	}
	host.Unlock()
	return cmd.Start()
}

// lift does not need a pre-write action on Linux because isolation never restricts the host process itself.
// After the write finishes, armed processes refresh namespace mounts for any replaced inodes.
func lift(_, _ []string) func() {
	if !armed() {
		return func() {}
	}
	return sync.OnceFunc(func() { renew(held()) })
}

// renew re-applies namespace mounts on kept paths after their inodes are replaced.
func renew(paths []string) {
	host.Lock()
	defer host.Unlock()
	if host.mode == Namespace {
		host.space.settle(paths)
	}
}

// halt ends the protection's background work: the active Landlock lane retires, and every lane stops waiting for the Pdeathsig
// children it started, so each lane's OS thread exits and signals those children the same way this process exiting does.
func halt() {
	host.Lock()
	if host.lane != nil {
		host.lane.retire()
		host.lane = nil
	}
	host.Unlock()
	lanes.Lock()
	defer lanes.Unlock()
	for l := range lanes.live {
		l.stop()
	}
}

// state probes and returns the current Linux mechanism state.
func state() State {
	host.Lock()
	defer host.Unlock()
	pick()
	s := State{Mode: host.mode, Why: host.why}
	switch host.mode {
	case Namespace:
		s.Fault = host.space.fault
	case Landlock:
		s.Version = host.version
	}
	return s
}

// elevates reports false under both Namespace (single-UID user namespace) and Landlock (PR_SET_NO_NEW_PRIVS).
func elevates() bool {
	host.Lock()
	defer host.Unlock()
	pick()
	return host.mode == None
}
