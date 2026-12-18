//go:build windows

package fence

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"
)

// barMask denies adding files, adding subdirectories, and deleting child entries on a kept folder.
const barMask = 0x2 | 0x4 | 0x40

var deleteAce = windows.NewLazySystemDLL("advapi32.dll").NewProc("DeleteAce")

// grip tracks the read-only-share handles and deny-new-entries ACEs held by this process.
// Lock order: kept.Mutex -> grip.Mutex -> yard.mu. Never hold grip.Mutex across blocking waits.
var grip struct {
	sync.Mutex
	handles map[string]windows.Handle
	barred  map[string]bool
	// Directories where the deny ACE was temporarily removed during active Writing() calls while unarmed.
	unbarred map[string]bool
	// Active Writing() brackets in this process. Handles are not re-acquired until this returns to 0.
	lifts int
	fault string
}

// hold opens a read-only-share handle on path unless one is already open. Caller must hold grip.Mutex.
func hold(path string) {
	if _, held := grip.handles[path]; held {
		return
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	h, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		grip.fault = "Some protected files could not be locked open (for example, if another program already has them open for writing): " + path + "."
		return
	}
	grip.handles[path] = h
}

// everyone returns the well-known Everyone SID.
func everyone() (*windows.SID, error) { return windows.CreateWellKnownSid(windows.WinWorldSid) }

// ours reports whether ace is the non-inherited deny-new-entries ACE placed by barDir.
func ours(ace *windows.ACCESS_ALLOWED_ACE, all *windows.SID) bool {
	return ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE && ace.Header.AceFlags&windows.INHERITED_ACE == 0 && ace.Mask == barMask &&
		windows.EqualSid((*windows.SID)(unsafe.Pointer(&ace.SidStart)), all)
}

// entries inspects the DACL of dir and returns the DACL, whether inheritance is blocked on it, and
// the indices of all ACEs matching ours.
func entries(dir string, all *windows.SID) (dacl *windows.ACL, protected bool, found []uint32, err error) {
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, false, nil, err
	}
	if ctrl, _, ctrlErr := sd.Control(); ctrlErr == nil {
		protected = ctrl&windows.SE_DACL_PROTECTED != 0
	}
	dacl, _, err = sd.DACL()
	if err != nil || dacl == nil {
		return nil, protected, nil, err
	}
	for i := uint32(0); ; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil {
			break
		}
		if ours(ace, all) {
			found = append(found, i)
		}
	}
	return dacl, protected, found, nil
}

// barDir adds the deny-new-entries ACE (inheritable to child containers) to dir if not already present.
func barDir(dir string) error {
	all, err := everyone()
	if err != nil {
		return err
	}
	dacl, _, found, err := entries(dir, all)
	if err != nil || len(found) > 0 {
		return err
	}
	var pinner runtime.Pinner
	pinner.Pin(all)
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{AccessPermissions: barMask, AccessMode: windows.DENY_ACCESS,
		Inheritance: windows.CONTAINER_INHERIT_ACE, Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID,
			TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(all)}}}, dacl)
	pinner.Unpin()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

// bar places the deny-new-entries ACE on dir and records it in grip.barred. Caller must hold grip.Mutex.
func bar(dir string) {
	if err := barDir(dir); err != nil {
		log.Debug().Err(err).Str("folder", dir).Msg("fence: could not add deny-new-entries ACE to protected folder")
		return
	}
	grip.barred[dir] = true
}

// barIfProtected adds the deny-new-entries ACE to a subdirectory that blocks DACL inheritance from its parent.
// Caller must hold grip.Mutex.
func barIfProtected(dir string) {
	all, err := everyone()
	if err != nil {
		return
	}
	_, protected, found, err := entries(dir, all)
	if err != nil {
		return
	}
	if protected || len(found) > 0 {
		bar(dir)
	}
}

// unbarDir removes our deny-new-entries ACE from dir on disk and reports whether any ACE was removed.
func unbarDir(dir string) bool {
	all, err := everyone()
	if err != nil {
		return false
	}
	dacl, _, found, err := entries(dir, all)
	if err != nil || len(found) == 0 {
		return false
	}
	for _, i := range slices.Backward(found) {
		if ok, _, _ := deleteAce.Call(uintptr(unsafe.Pointer(dacl)), uintptr(i)); ok == 0 {
			return false
		}
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		log.Error().Err(err).Str("folder", dir).Msg("fence: could not remove deny-new-entries ACE from folder")
		return false
	}
	return true
}

// unbarTree removes our deny-new-entries ACE from root and any subdirectory beneath it (including
// SE_DACL_PROTECTED subfolders) and returns the directories where an ACE was actually removed.
func unbarTree(root string) []string {
	var removed []string
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if unbarDir(path) {
			removed = append(removed, path)
		}
		return nil
	})
	return removed
}

// unbar removes our deny-new-entries ACE from dir and removes it from grip.barred. Caller must hold grip.Mutex.
func unbar(dir string) {
	delete(grip.barred, dir)
	unbarDir(dir)
}

// yard coordinates handle holds across multiple icebath processes running under the same user account.
// Holders keep a shared byte-range lock on gate and listen on wake. A writer signals wake and acquires
// an exclusive lock on gate, and holders close their handles and release the shared lock until the write finishes.
var yard struct {
	once sync.Once
	// Primary manual-reset event (Local\ for interactive sessions, Global\ for Session 0 services).
	wake windows.Handle
	// Optional Global\ event handle opened in an interactive session when a Session 0 service created that event.
	global windows.Handle
	// UTF-16 name of Global\icebath-fence-<sid> for signaling Session 0 services from interactive sessions.
	globalName *uint16
	// Gate lock file with byte 0 locked shared by holders and exclusively by writers.
	gate windows.Handle

	// Serializes non-blocking LockFileEx/UnlockFileEx calls and protects shared/whole flags and the listener fields.
	mu            sync.Mutex
	shared, whole bool
	// True while the wake listener runs
	listening bool
	// Unnamed manual-reset event set when the protection ends, so the wake listener returns, or 0 while no listener runs
	stop windows.Handle
}

// holdsAll is true because the handles and deny ACEs hold kept paths against every process, this one included.
const holdsAll = true

// Maximum time a writer waits for holders to release the gate, or a listener waits for a writer to clear wake.
const yardWait = 5 * time.Second

// meet opens or creates the per-account gate file and wake event once.
// Interactive sessions always use Local\ so elevated and non-elevated processes in the same session share
// the exact same event. Session 0 services use Global\ so interactive clients can also wake them.
func meet() {
	yard.once.Do(func() {
		token := windows.GetCurrentProcessToken()
		user, err := token.GetTokenUser()
		if err != nil {
			return
		}
		sid := user.User.Sid.String()
		dir, err := os.UserCacheDir()
		if err != nil {
			return
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		file, err := windows.UTF16PtrFromString(filepath.Join(dir, "icebath-fence-"+sid+".gate"))
		if err != nil {
			return
		}
		gate, err := windows.CreateFile(file, windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			return
		}
		var session uint32
		inSession0 := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) == nil && session == 0
		spaces := []string{`Local\`, `Global\`}
		if inSession0 {
			spaces = []string{`Global\`, `Local\`}
		}
		var wake windows.Handle
		for _, space := range spaces {
			name, nameErr := windows.UTF16PtrFromString(space + "icebath-fence-" + sid)
			if nameErr != nil {
				continue
			}
			// CreateEvent returns a valid handle along with ERROR_ALREADY_EXISTS if the event already exists.
			if wake, _ = windows.CreateEvent(nil, 1, 0, name); wake != 0 {
				break
			}
		}
		if wake == 0 {
			windows.CloseHandle(gate)
			return
		}
		if !inSession0 {
			if name, nameErr := windows.UTF16PtrFromString(`Global\icebath-fence-` + sid); nameErr == nil {
				yard.globalName = name
				if h, openErr := windows.OpenEvent(windows.EVENT_MODIFY_STATE|windows.SYNCHRONIZE, false, name); openErr == nil && h != 0 {
					yard.global = h
				}
			}
		}
		yard.wake, yard.gate = wake, gate
	})
}

// watchYard starts the background wake listener when this process holds files and none runs, until the protection ends.
func watchYard() {
	if meet(); yard.wake == 0 {
		return
	}
	yard.mu.Lock()
	defer yard.mu.Unlock()
	if yard.listening || life.over.Load() {
		return
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return
	}
	yard.stop, yard.listening = stop, true
	life.work.Add(1)
	go listen(stop)
}

// signalWake sets or clears the wake event (and any reachable Global\ event for Session 0 services).
func signalWake(on bool) {
	if yard.wake == 0 {
		return
	}
	set := func(h windows.Handle) {
		if on {
			windows.SetEvent(h)
		} else {
			windows.ResetEvent(h)
		}
	}
	set(yard.wake)
	if yard.global != 0 {
		set(yard.global)
		return
	}
	if yard.globalName != nil {
		if h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE|windows.SYNCHRONIZE, false, yard.globalName); err == nil && h != 0 {
			set(h)
			windows.CloseHandle(h)
		}
	}
}

// gateLock attempts a LockFileEx on byte 0 of yard.gate. Caller must hold yard.mu and pass wait=false
// so no mutex is ever held across a blocking lock wait.
func gateLock(whole, wait bool) bool {
	var flags uint32
	if whole {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	if !wait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	return windows.LockFileEx(yard.gate, flags, 0, 1, 0, &windows.Overlapped{}) == nil
}

// gateUnlock releases the lock on byte 0 of yard.gate. Caller must hold yard.mu.
func gateUnlock() { windows.UnlockFileEx(yard.gate, 0, 1, 0, &windows.Overlapped{}) }

// signaled reports whether any wake event is currently signaled.
func signaled() bool {
	if state, _ := windows.WaitForSingleObject(yard.wake, 0); state == windows.WAIT_OBJECT_0 {
		return true
	}
	if yard.global != 0 {
		if state, _ := windows.WaitForSingleObject(yard.global, 0); state == windows.WAIT_OBJECT_0 {
			return true
		}
	}
	return false
}

// tryAcquireShared attempts a non-blocking shared lock on yard.gate. Safe to call under grip.Mutex.
func tryAcquireShared() bool {
	if meet(); yard.wake == 0 {
		return true
	}
	watchYard()
	yard.mu.Lock()
	defer yard.mu.Unlock()
	if yard.whole {
		return false
	}
	if yard.shared {
		return true
	}
	if gateLock(false, false) {
		yard.shared = true
		return true
	}
	return false
}

// acquireShared polls for a shared lock on yard.gate without holding grip.Mutex or yard.mu while waiting.
func acquireShared(shouldStop func() bool) bool {
	if meet(); yard.wake == 0 {
		return true
	}
	watchYard()
	for {
		if shouldStop() {
			return false
		}
		yard.mu.Lock()
		if yard.whole {
			yard.mu.Unlock()
			return false
		}
		if yard.shared {
			yard.mu.Unlock()
			return true
		}
		if gateLock(false, false) {
			yard.shared = true
			yard.mu.Unlock()
			return true
		}
		yard.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
}

// leaveLocked releases the shared lock on yard.gate once all handles in this process are closed.
// Caller must hold grip.Mutex.
func leaveLocked() {
	if len(grip.handles) > 0 {
		return
	}
	yard.mu.Lock()
	if yard.shared {
		gateUnlock()
		yard.shared = false
	}
	yard.mu.Unlock()
}

// claim wakes other icebath processes and takes the exclusive lock on yard.gate, using wall-clock
// elapsed time so Windows' 15.625ms timer tick cannot inflate the 5-second timeout.
// Must be called without holding grip.Mutex or yard.mu.
func claim() {
	if meet(); yard.wake == 0 {
		return
	}
	yard.mu.Lock()
	if yard.whole {
		yard.mu.Unlock()
		return
	}
	if yard.shared {
		gateUnlock()
		yard.shared = false
	}
	yard.mu.Unlock()

	start := time.Now()
	nextSignal := start.Add(200 * time.Millisecond)
	signalWake(true)
	for {
		yard.mu.Lock()
		got := yard.whole
		if !got {
			got = gateLock(true, false)
			yard.whole = got
		}
		yard.mu.Unlock()
		if got {
			break
		}
		now := time.Now()
		if now.Sub(start) >= yardWait {
			break
		}
		if !now.Before(nextSignal) {
			// Re-signal in case a holder re-acquired the gate between polls.
			signalWake(true)
			nextSignal = now.Add(200 * time.Millisecond)
		}
		time.Sleep(2 * time.Millisecond)
	}
	signalWake(false)
}

// releaseWhole releases the exclusive lock on yard.gate if held.
func releaseWhole() {
	yard.mu.Lock()
	if yard.whole {
		gateUnlock()
		yard.whole = false
	}
	yard.mu.Unlock()
}

// listen waits for wake signals from other icebath writers, closes all handles and releases the shared
// gate lock (without wiping grip.barred), waits for the writer to finish, and re-acquires holds outside grip.Mutex.
// It returns once stop is set when the protection ends.
func listen(stop windows.Handle) {
	defer func() {
		yard.mu.Lock()
		windows.CloseHandle(stop)
		yard.stop, yard.listening = 0, false
		yard.mu.Unlock()
		life.work.Done()
	}()
	// The stop event comes first, so it wins over a wake signaled at the same moment.
	handles := []windows.Handle{stop, yard.wake}
	if yard.global != 0 {
		handles = append(handles, yard.global)
	}
	for {
		state, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
		if err != nil || state == windows.WAIT_OBJECT_0 || state >= windows.WAIT_OBJECT_0+uint32(len(handles)) {
			return
		}
		grip.Lock()
		yielded := grip.lifts == 0 && len(grip.handles) > 0
		if yielded {
			for path, h := range grip.handles {
				windows.CloseHandle(h)
				delete(grip.handles, path)
			}
			// Keep grip.barred intact so unkeeping a path still removes its deny ACE on disk.
			leaveLocked()
		}
		grip.Unlock()
		// Wait up to yardWait for the writer to clear wake after taking the gate, in steps the stop event cuts short.
		for start := time.Now(); signaled() && time.Since(start) < yardWait; {
			if state, _ := windows.WaitForSingleObject(stop, 2); state == windows.WAIT_OBJECT_0 {
				return
			}
		}
		if signaled() {
			signalWake(false)
		}
		if yielded && armed() {
			renew(held())
		}
	}
}

// grabLocked opens read-only-share handles on all entries in paths and ensures deny ACEs are set on kept
// folders and any SE_DACL_PROTECTED subfolders. Caller must hold grip.Mutex and the shared gate lock.
func grabLocked(paths []string) {
	grip.fault = ""
	for _, p := range paths {
		st, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if st.IsDir() {
			bar(p)
		}
		filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if path != p && d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
				barIfProtected(path)
			}
			hold(path)
			return nil
		})
	}
}

// releaseHandlesLocked closes handles matching among unless keep says they remain protected.
// Caller must hold grip.Mutex.
func releaseHandlesLocked(among []string, keep func(path string) bool) {
	for path, h := range grip.handles {
		if reaches(path, among) && !keep(path) {
			windows.CloseHandle(h)
			delete(grip.handles, path)
		}
	}
}

// releaseLocked closes handles and removes deny ACEs for entries no longer kept.
// Caller must hold grip.Mutex.
func releaseLocked(among []string, keep func(path string) bool) {
	releaseHandlesLocked(among, keep)
	for dir := range grip.barred {
		if reaches(dir, among) && !keep(dir) {
			unbar(dir)
		}
	}
}

// apply releases handles and ACEs for removed paths and acquires them for newly kept paths, which holds them against commands started
// while nothing is kept as well. Because Keep calls apply while holding kept.Mutex, apply never blocks waiting on another writer's
// gate. If the gate is currently held exclusively by another process, a background goroutine finishes grabbing once free.
func apply(paths []string, _ bool) bool {
	grip.Lock()
	if grip.handles == nil {
		grip.handles, grip.barred = map[string]windows.Handle{}, map[string]bool{}
	}
	releaseLocked(nil, func(path string) bool {
		return slices.ContainsFunc(paths, func(k string) bool { return within(path, k) })
	})
	deferRenew := false
	if grip.lifts == 0 && len(paths) > 0 {
		if tryAcquireShared() {
			grabLocked(paths)
		} else {
			deferRenew = true
		}
	}
	leaveLocked()
	grip.Unlock()
	if deferRenew && !life.over.Load() {
		life.work.Add(1)
		go func() {
			defer life.work.Done()
			if armed() {
				renew(held())
			}
		}()
	}
	return true
}

// start runs cmd directly because handles and DACL entries enforce protection across all processes.
func start(cmd *exec.Cmd, _ []string) error { return cmd.Start() }

// candidateDirs collects directories that may have a deny-new-entries ACE for the target paths.
func candidateDirs(barred map[string]bool, paths, among []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		if !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	for dir := range barred {
		if reaches(dir, among) {
			add(dir)
		}
	}
	for _, p := range paths {
		if reaches(p, among) {
			if st, err := os.Lstat(p); err == nil && st.IsDir() {
				add(p)
			}
		}
	}
	for _, a := range among {
		if st, err := os.Lstat(a); err == nil && st.IsDir() {
			add(a)
		} else {
			add(filepath.Dir(a))
		}
	}
	return out
}

// lift opens kept paths reaching among for a write by this process, waking other icebath processes to
// release their handles and removing any on-disk deny ACEs (even when barred by another process or when
// this process is unarmed). The returned cleanup function is idempotent via sync.OnceFunc.
func lift(paths, among []string) func() {
	grip.Lock()
	grip.lifts++
	if grip.handles == nil {
		grip.handles, grip.barred = map[string]windows.Handle{}, map[string]bool{}
	}
	if grip.unbarred == nil {
		grip.unbarred = map[string]bool{}
	}
	releaseHandlesLocked(among, func(string) bool { return false })
	dirs := candidateDirs(grip.barred, paths, among)
	grip.Unlock()

	// Claim exclusive gate outside grip.Mutex so other callers are never blocked during the wait.
	claim()

	var removed []string
	for _, dir := range dirs {
		removed = append(removed, unbarTree(dir)...)
	}
	if len(removed) > 0 {
		grip.Lock()
		for _, dir := range removed {
			delete(grip.barred, dir)
			grip.unbarred[dir] = true
		}
		grip.Unlock()
	}

	hadPaths := len(paths) > 0
	return sync.OnceFunc(func() {
		isArmed := armed()
		nowPaths := held()
		grip.Lock()
		grip.lifts--
		if grip.lifts > 0 {
			grip.Unlock()
			return
		}
		toRestore := grip.unbarred
		grip.unbarred = nil
		grip.Unlock()

		if !isArmed {
			for dir := range toRestore {
				if !hadPaths || slices.ContainsFunc(nowPaths, func(k string) bool { return within(dir, k) }) {
					_ = barDir(dir)
				}
			}
			releaseWhole()
			return
		}
		// Re-apply deny ACEs while still holding the exclusive gate, then downgrade to shared via renew.
		for _, p := range nowPaths {
			if st, err := os.Lstat(p); err == nil && st.IsDir() {
				_ = barDir(p)
			}
		}
		releaseWhole()
		renew(held())
	})
}

// renew waits for the shared gate outside grip.Mutex, then re-acquires handles and deny ACEs for kept paths.
func renew(paths []string) {
	if len(paths) == 0 {
		grip.Lock()
		leaveLocked()
		grip.Unlock()
		return
	}
	shouldStop := func() bool {
		if !armed() {
			return true
		}
		grip.Lock()
		stop := grip.lifts > 0
		grip.Unlock()
		return stop
	}
	if !acquireShared(shouldStop) {
		return
	}
	// Refresh kept paths before taking grip.Mutex so we enforce the latest set after waiting.
	latest := held()
	grip.Lock()
	defer grip.Unlock()
	if grip.handles == nil {
		grip.handles, grip.barred = map[string]windows.Handle{}, map[string]bool{}
	}
	if grip.lifts == 0 && len(latest) > 0 {
		grabLocked(latest)
	}
	leaveLocked()
}

// halt ends the protection's background work: the wake listener returns, and this process closes the handles it holds on kept paths
// and releases its shared lock on the gate, since no listener answers another process's write after that. Deny ACEs stay on disk, the
// same as when this process exits, and holds deferred while another process wrote see the protection ended and return.
func halt() {
	yard.mu.Lock()
	if yard.stop != 0 {
		windows.SetEvent(yard.stop)
	}
	yard.mu.Unlock()
	grip.Lock()
	defer grip.Unlock()
	for path, h := range grip.handles {
		windows.CloseHandle(h)
		delete(grip.handles, path)
	}
	leaveLocked()
}

func state() State {
	grip.Lock()
	defer grip.Unlock()
	return State{Mode: Handles, Fault: grip.fault}
}

// elevates reports true because handles and DACLs do not strip privilege elevation from child processes.
func elevates() bool { return true }
