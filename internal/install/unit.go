package install

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TaskVariable names the scheduled task that started this process. The launcher icebath writes for the task sets it, the way systemd
// sets INVOCATION_ID, so the server knows which task supervises it.
const TaskVariable = "ICEBATH_TASK"

// LaunchVariable says how the launcher of a Task was started: empty by the task scheduler, and launchStartup by the account's Startup
// folder.
const LaunchVariable = "ICEBATH_LAUNCH"

// launchStartup is the value a launcher the Startup folder started sets in LaunchVariable.
const launchStartup = "startup"

// definitionLock is the lock file, inside the settings folder, that one install, removal or rewrite of the folder's service
// definition holds at a time, whichever icebath process runs it.
const definitionLock = "service" + string(filepath.Separator) + "definition.lock"

// errDefining refuses an install or removal while another one of the same settings folder is under way.
var errDefining = &Refusal{Code: ServiceCommandFailed, Said: "Another install or removal of the icebath server service of this settings " +
	"folder is under way. Try again once it finishes."}

// defining takes the definition lock of the settings folder dir, waiting up to managerWait for an install or removal under way in
// another process, and returns what releases it.
func defining(ctx context.Context, dir string) (func(), error) {
	release, err := fsx.Lock(ctx, filepath.Join(dir, definitionLock), managerWait)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errDefining
	}
	return release, nil
}

// States of a service as its service manager reports them.
const (
	UnitStopped  = "stopped"
	UnitStarting = "starting"
	UnitRunning  = "running"
	UnitStopping = "stopping"
	UnitFailed   = "failed"
)

// managerWait bounds each service manager command.
const managerWait = 10 * time.Second

// definitionMost is the largest service definition or environment file read.
const definitionMost = 1 << 20

// restartMark is the file, inside the settings folder, a server under a scheduled task leaves behind when it exits in order to be
// started again. The task's launcher starts the server again while the file exists.
const restartMark = "service" + string(filepath.Separator) + "restart"

// stopMark is the marker file inside the settings folder written before stopping a Task or Startup server, so a non-zero exit status
// (including forced termination) finishes the launcher cleanly with status 0 instead of triggering a respawn.
const stopMark = "service" + string(filepath.Separator) + "stop"

// MarkRestart leaves the restart mark in the settings folder dir, so the launcher of the Task that runs its server starts the server again
// as soon as it exits. undo removes the mark again, for a restart that did not go ahead.
func MarkRestart(dir string) (undo func(), err error) {
	os.Remove(filepath.Join(dir, stopMark))
	path := filepath.Join(dir, restartMark)
	if err := fsx.Write(path, nil, 0o600); err != nil {
		return func() {}, refused(ServiceCommandFailed, "The restart mark "+path+" could not be written: "+err.Error()+".")
	}
	return func() { os.Remove(path) }, nil
}

// HeldExit is the status a server ends with when another server already serves its settings folder. Every service definition icebath
// writes leaves such a server stopped instead of starting it again, which would only find the folder held again, and the service takes
// the folder over at its next start.
const HeldExit = 69

// ownedMark starts the first line of every service definition icebath writes, so icebath rewrites and removes only its own.
const ownedMark = "Written by icebath"

// Unit is an OS service definition that runs the icebath server for one settings folder.
type Unit struct {
	Supervisor
	// Definition file, empty where the service manager keeps the definition itself.
	File string
	// Program the definition starts, and the settings folder that program serves.
	Program, Folder string
	// Arguments the definition passes the program after its path, which icebath ignores, since it takes none. A definition icebath
	// writes passes none.
	Arguments []string
	// Account the service runs as, empty for the account of this process.
	Account string
	// One of the Unit states.
	State string
	// Enabled reports that the service manager starts the service at sign-in or boot. Lingers reports that it keeps running while
	// nobody is signed in. Manual reports that it starts only when asked, never at sign-in or boot.
	Enabled, Lingers, Manual bool
	// Owned reports that icebath wrote the definition.
	Owned bool
	// loaded reports that the service manager holds the definition in memory, where the manager distinguishes that from installed.
	// outdated reports that what it holds is another definition than the file, which takes effect once it loads the file again.
	loaded, outdated bool
	// printed is the file the service manager writes the service's error output to, where it writes one.
	printed string
	// search is the program search path the definition gives the service, which a rewrite keeps.
	search string
	// grace is how long the definition lets the server stop before the service manager kills it, zero when it does not say.
	grace time.Duration
	// defined is the fingerprint of the definition the service manager registered, where it keeps the definition itself and icebath
	// recorded one in it, so a refresh can tell an identical definition from a changed one.
	defined string
}

// tailLines and tailBytes bound what Tail returns and reads of a service's output.
const (
	tailLines = 15
	tailBytes = 64 << 10
)

// Tail returns the last lines the service printed, with secrets scrubbed, or empty when its service manager keeps no output this
// account can read. A server that fails while it starts says why there, before its own log files exist.
func (u Unit) Tail(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	var kept []string
	for line := range strings.Lines(u.output(ctx)) {
		if line = strings.TrimRight(line, " \t\r\n"); strings.TrimSpace(line) != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) > tailLines {
		kept = kept[len(kept)-tailLines:]
	}
	return redact.LogText(strings.Join(kept, "\n"))
}

// fileTail reads the last tailBytes of a log file.
func fileTail(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Mode().IsRegular() && info.Size() > tailBytes {
		file.Seek(-tailBytes, io.SeekEnd)
	}
	data, _ := io.ReadAll(io.LimitReader(file, tailBytes))
	return string(data)
}

// Outdated reports that the service manager holds an earlier definition of the service than its file, which it takes once the service
// restarts, as launchd does after the file was rewritten.
func (u Unit) Outdated() bool {
	return u.outdated
}

// Stale reports whether the definition starts another program than this icebath, which an update that moved the binary or a second
// installation leaves behind.
func (u Unit) Stale() bool {
	here, err := starter()
	return u.Program != "" && err == nil && folded(u.Program) != folded(here)
}

// Codes of a Refusal.
const (
	// The service manager could not be asked about a service that serves the folder.
	ManagerUnavailable = "service_manager_unavailable"
	// The service is masked, so nothing may start it.
	ServiceMasked = "service_masked"
	// The service manager reports a state icebath does not know.
	ServiceStateUnknown = "service_state_unknown"
	// The definition the service manager runs could not be matched to the one on disk.
	ServiceUnverified = "service_identity_unverified"
	// The service runs as another account, so this account can neither start nor reach it.
	ServiceAccountMismatch = "service_account_mismatch"
	// More than one service serves the folder.
	ServiceScopeConflict = "service_scope_conflict"
	// The service is turned off, so the service manager refuses to start it.
	ServiceDisabled = "service_disabled"
	// The last run of the service failed and the service manager holds it in that state.
	ServiceFailed = "service_failed"
	// The service manager refused the start, stop or restart.
	ServiceCommandFailed = "service_command_failed"
	// This computer has no service manager icebath can install a service with.
	ServiceUnsupported = "service_unsupported"
	// The definition was not written by icebath, so icebath does not change it.
	ServiceForeign = "service_foreign"
)

// Refusal says why the service of a settings folder cannot be used, with a stable code and sentences that say what to do.
type Refusal struct {
	Code string
	Said string
	// Conflict reports that two definitions claim the folder, which a client treats as a conflict instead of an unreachable server.
	Conflict bool
}

func (r *Refusal) Error() string {
	return r.Said
}

// refused builds a Refusal.
func refused(code, said string) *Refusal {
	return &Refusal{Code: code, Said: said}
}

// unitChanges counts the changes this process starts to service definitions and to the state of services. A UnitOf caller shares only
// an answer from a query that began after the last of them, so a caller never reads what the service looked like before its own change.
var unitChanges atomic.Uint64

// unitLook is a UnitOf query in flight. Callers that ask about the same settings folder at the same moment share its answer.
type unitLook struct {
	done chan struct{}
	// since is unitChanges when the query began.
	since uint64
	unit  Unit
	has   bool
	err   error
	// cut reports that the others cannot use the answer: the caller that ran the query saw its context end first, or the query panicked.
	cut bool
}

// unitLooks holds the UnitOf queries in flight in this process, by settings folder. Its map is made by the first query.
var unitLooks struct {
	sync.Mutex
	byDir map[string]*unitLook
}

// UnitOf finds the installed OS service that runs the icebath server for the settings folder dir. It returns false when none serves
// the folder, and a *Refusal when one does but cannot be used: the service manager does not answer, the service is masked or runs as
// another account, or two services claim the folder. Callers that ask about the same folder while a query that began after this
// process last changed a service is still running share its answer, so one start that asks in several places at once asks the service
// manager once. A caller stops waiting when its context ends first, and a caller that waited on a query that its runner abandoned asks
// again.
func UnitOf(ctx context.Context, dir string) (Unit, bool, error) {
	key := filepath.Clean(dir)
	for {
		unitLooks.Lock()
		look, shared := unitLooks.byDir[key]
		if !shared || look.since != unitChanges.Load() {
			look, shared = &unitLook{done: make(chan struct{}), since: unitChanges.Load(), cut: true}, false
			if unitLooks.byDir == nil {
				unitLooks.byDir = map[string]*unitLook{}
			}
			unitLooks.byDir[key] = look
		}
		unitLooks.Unlock()
		if !shared {
			return look.ask(ctx, key, dir)
		}
		select {
		case <-ctx.Done():
			return Unit{}, false, ctx.Err()
		case <-look.done:
		}
		if !look.cut {
			return look.unit, look.has, look.err
		}
	}
}

// ask runs the query that l stands for, for dir, which unitLooks keeps under key, and gives its answer to the callers that wait on it.
func (l *unitLook) ask(ctx context.Context, key, dir string) (Unit, bool, error) {
	defer func() {
		unitLooks.Lock()
		if unitLooks.byDir[key] == l {
			delete(unitLooks.byDir, key)
		}
		unitLooks.Unlock()
		close(l.done)
	}()
	l.unit, l.has, l.err = unitOf(ctx, dir)
	l.cut = ctx.Err() != nil
	return l.unit, l.has, l.err
}

// unitOf is UnitOf for one caller, asking the service manager itself.
func unitOf(ctx context.Context, dir string) (Unit, bool, error) {
	found, err := units(ctx, dir)
	if err != nil {
		return Unit{}, false, err
	}
	switch len(found) {
	case 0:
		return Unit{}, false, nil
	case 1:
		if found[0].Account != "" {
			return found[0], true, refused(ServiceAccountMismatch, capital(found[0].Said())+" runs the icebath server for this settings folder as the account "+
				found[0].Account+", so this account can neither start nor reach it. Start it as that account, or use another settings folder.")
		}
		return found[0], true, nil
	}
	return found[0], true, &Refusal{Code: ServiceScopeConflict, Conflict: true, Said: capital(found[0].Said()) + " and " + found[1].Said() +
		" both run the icebath server for this settings folder. Remove one of them."}
}

// capital capitalizes the first letter of a description that starts a sentence.
func capital(said string) string {
	if said == "" {
		return said
	}
	return strings.ToUpper(said[:1]) + said[1:]
}

// Start asks the service manager to start the service without waiting for the server to be ready.
func (u Unit) Start(ctx context.Context) error {
	if u.Kind == "" {
		return refused(ServiceUnsupported, "No icebath server service is installed for this settings folder.")
	}
	unitChanges.Add(1)
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	return u.start(ctx)
}

// Stop asks the service manager to stop the service.
func (u Unit) Stop(ctx context.Context) error {
	if u.Kind == "" {
		return refused(ServiceUnsupported, "No icebath server service is installed for this settings folder.")
	}
	unitChanges.Add(1)
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	return u.stop(ctx)
}

// Restart asks the service manager to stop the service and start it again, which also puts a rewritten definition into effect.
func (u Unit) Restart(ctx context.Context) error {
	if u.Kind == "" {
		return refused(ServiceUnsupported, "No icebath server service is installed for this settings folder.")
	}
	unitChanges.Add(1)
	// A restart that loads the definition anew waits for the server to finish stopping, which the definition lets take its stop budget.
	ctx, cancel := context.WithTimeout(ctx, managerWait+cmp.Or(u.grace, defaultStop))
	defer cancel()
	return u.restart(ctx)
}

// Backend returns the kind of service manager an install would use for this account on this computer, or a sentence that says why
// none can be used and how to keep the server running instead.
func Backend() (kind, why string) {
	return backend()
}

// Enroll writes the service definition that runs this icebath as the server of the settings folder dir and turns it on at sign-in. It
// rewrites a definition icebath wrote before, so a moved binary is picked up, and refuses to touch one it did not write. boot also
// keeps the service running while nobody is signed in, where the service manager allows it. manual leaves the service off at sign-in
// and boot instead, so it runs only when started, and overrides boot. It returns the unit and what was done, one sentence a line, and
// does not start the service. stop is how long the service manager lets the server stop before it kills it, zero for defaultStop.
func Enroll(ctx context.Context, dir string, boot, manual bool, stop time.Duration) (Unit, []string, error) {
	exe, err := starter()
	if err != nil {
		return Unit{}, nil, refused(ServiceUnsupported, err.Error()+" No service was written.")
	}
	unitChanges.Add(1)
	// A service manager this account has but that is not running yet, such as a systemd manager after a remote sign-in, is brought up.
	woke := awaken(ctx)
	if kind, why := backend(); kind == "" {
		return Unit{}, nil, refused(ServiceUnsupported, why)
	}
	if temporary(dir) {
		return Unit{}, nil, refused(ServiceUnsupported, "The settings folder "+dir+" is inside a temporary folder, which the system empties, "+
			"so a service would start a server whose settings are gone. Use a settings folder outside the temporary folder, then install the "+
			"service again.")
	}
	existing, has, err := UnitOf(ctx, dir)
	if refusal, ok := errors.AsType[*Refusal](err); ok && refusal.Code != ManagerUnavailable {
		return existing, nil, err
	}
	if has && !existing.Owned {
		return existing, nil, refused(ServiceForeign, capital(existing.Said())+" already runs the icebath server for this settings folder and was not "+
			"written by icebath. Change it where it is defined.")
	}
	if has && !existing.rewritable() {
		return existing, nil, elsewhere(existing)
	}
	release, err := defining(ctx, dir)
	if err != nil {
		return existing, nil, err
	}
	defer release()
	unit, lines, err := enroll(ctx, fsx.Resolved(filepath.Clean(dir)), launchPath(exe), shape{search: os.Getenv("PATH"),
		boot: boot && !manual, manual: manual, stop: cmp.Or(stop, defaultStop)})
	if woke != "" {
		lines = append([]string{woke}, lines...)
	}
	return unit, lines, err
}

// defaultStop is how long a service definition lets the server stop when nothing says how long a stop needs.
const defaultStop = 120 * time.Second

// shape is how a service definition runs the server, beyond the program and the settings folder.
type shape struct {
	// search is the program search path the definition gives the server.
	search string
	// boot keeps the service running while nobody is signed in, where the service manager allows it. manual leaves it off at sign-in
	// and boot, so it runs only when started. off keeps a service that starts by itself turned off, as the person turned it off
	// before a rewrite.
	boot, manual, off bool
	// refresh marks a rewrite of an installed definition, which leaves a definition that already reads as this build writes it
	// untouched, so the service manager reloads and registers nothing. startup marks one that is a Startup folder entry, which a
	// refresh keeps as one.
	refresh, startup bool
	// stop is how long the service manager lets the server stop before it kills it.
	stop time.Duration
	// check asks a refresh whether it would write anything, and writes nothing: enroll then returns one line when the definition
	// differs from what this build writes, and none when it already reads the same. seen is the definition UnitOf found for the
	// folder. Where the service manager keeps the definition itself, a check compares against seen rather than asking the manager again.
	check bool
	seen  Unit
}

// differs is the line a check returns for a definition at file that a refresh would write again.
func differs(file string) []string {
	return []string{file + " differs from what this build writes."}
}

// seconds writes a stop budget in whole seconds, rounded up, as service definitions take it.
func seconds(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}

// temporary reports whether dir lies in a folder the system empties, where a service would start a server whose settings may be gone.
func temporary(dir string) bool {
	here := folded(dir)
	for _, root := range []string{os.TempDir(), "/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp"} {
		if filepath.IsAbs(root) && fsx.Within(here, folded(root)) {
			return true
		}
	}
	return false
}

// s6Commands is the folder s6-overlay keeps its programs in. Only processes inside its supervision tree have it on their search path,
// so a shell opened with docker exec does not.
const s6Commands = "/command"

// S6Program returns the path of the s6 program name: the one on the program search path, else the one s6-overlay keeps in s6Commands,
// else name itself, which then fails as a missing program.
func S6Program(name string) string {
	if found, err := exec.LookPath(name); err == nil {
		return found
	}
	if path := filepath.Join(s6Commands, name); fsx.Executable(path) {
		return path
	}
	return name
}

// ServiceCommand builds an external service manager command with a sanitized machine environment and, on Linux, this account's runtime
// folder, session bus, and runit service directory.
func ServiceCommand(ctx context.Context, argv ...string) *exec.Cmd {
	return serviceCommand(ctx, argv...)
}

// launchPath returns the path a service definition starts exe by: a link on the program search path that leads to exe, which a package
// manager keeps pointing at the installed release when it replaces the versioned folder exe lives in, else exe itself.
func launchPath(exe string) string {
	found, err := exec.LookPath(filepath.Base(exe))
	if err != nil || !filepath.IsAbs(found) {
		return exe
	}
	if found = filepath.Clean(found); found == exe || folded(found) != folded(exe) {
		return exe
	}
	return found
}

// another refuses writing over a definition icebath wrote at file for another settings folder, which two folders share when their
// service names agree, such as the default settings folders of two home folders. folder is the settings folder that definition serves.
func another(file, folder, dir string) error {
	if folder == "" || folded(folder) == folded(dir) {
		return nil
	}
	return refused(ServiceForeign, "The file "+file+" runs the icebath server for the settings folder "+folder+", not for "+dir+". Remove "+
		"that service from an icebath that uses "+folder+", then install the service again.")
}

// elsewhere refuses to rewrite a definition that sits where this process does not write definitions, such as a system service seen
// by an ordinary account. Writing would leave a second definition for the same settings folder.
func elsewhere(u Unit) *Refusal {
	return refused(ServiceForeign, capital(u.Said())+" was installed by another account or with other rights than this process has, so "+
		"it was not rewritten. Install the service again the way it was installed first.")
}

// ErrForeign reports a service definition that Refresh leaves alone: icebath did not write it, or it starts the icebath of another
// installation, which OtherInstall reports.
var ErrForeign = errors.New("The service definition was not written by icebath for this installation, so it was left as it is.")

// OtherInstall reports a definition icebath wrote that starts the icebath of another installation, which a refresh leaves alone, so an
// update of one installation never points the service of another at itself. It matches ErrForeign.
type OtherInstall struct {
	// Said names the definition, and Program is the icebath it starts.
	Said, Program string
}

func (o *OtherInstall) Error() string {
	return capital(o.Said) + " starts the icebath at " + o.Program + ", another installation than this one, so it was left as it is."
}

// Is makes an OtherInstall match ErrForeign.
func (o *OtherInstall) Is(target error) bool {
	return target == ErrForeign
}

// Refresh rewrites the service definition of the supervisor sup when icebath wrote it and it differs from what this build writes for
// program, and has the service manager take the new definition. A release can change the definition it writes, and a service manager
// starts a server from the definition it holds, so an update refreshes the definition before it restarts the server. The settings
// folder is the one the live server under sup serves, and RefreshFolder rewrites the definition of a folder whose server does not run. The
// definition keeps the stop budget it gives the server, which Daemon.Refresh sets from this server's settings for its own folder. It
// reports whether anything was rewritten, and ErrForeign for a definition icebath did not write or one that starts another
// installation.
func Refresh(ctx context.Context, sup Supervisor, program string) (bool, error) {
	return refresh(ctx, sup, program, 0)
}

// refresh is Refresh with the stop budget the definition gets, zero to keep the one it has.
func refresh(ctx context.Context, sup Supervisor, program string, stop time.Duration) (bool, error) {
	dir := ""
	for _, process := range Processes() {
		if process.Purpose == Server && process.Supervisor == sup {
			dir = process.Settings
		}
	}
	if dir == "" || sup.Kind == "" || program == "" {
		return false, nil
	}
	unit, has, err := UnitOf(ctx, dir)
	switch {
	case err != nil:
		return false, err
	case !has || unit.Kind != sup.Kind || unit.Name != sup.Name:
		return false, nil
	}
	return rewrite(ctx, unit, dir, program, stop)
}

// RefreshFolder rewrites the service definition icebath wrote for the settings folder dir when this build writes it differently for
// program, whether or not its server runs, so a service that is installed but stopped starts the new program with the new definition
// at the next sign-in or boot. The definition keeps the stop budget it gives the server. It returns the supervisor of the definition and
// whether anything was rewritten, and ErrForeign for a definition icebath did not write or one that starts another installation.
func RefreshFolder(ctx context.Context, dir, program string) (Supervisor, bool, error) {
	return refreshFolder(ctx, dir, program, 0)
}

// refreshFolder is RefreshFolder with the stop budget the definition gets, zero to keep the one it has.
func refreshFolder(ctx context.Context, dir, program string, stop time.Duration) (Supervisor, bool, error) {
	if program == "" {
		return Supervisor{}, false, nil
	}
	unit, has, err := UnitOf(ctx, dir)
	switch {
	case err != nil:
		return unit.Supervisor, false, err
	case !has:
		return Supervisor{}, false, nil
	}
	changed, err := rewrite(ctx, unit, dir, program, stop)
	return unit.Supervisor, changed, err
}

// rewrite writes the definition of unit again for program when this build writes it differently, and reports whether it did. The
// rewrite keeps the settings folder, the search path, whether the service outlasts a sign-out, whether it starts only when asked, and a
// service the person turned off stays off. stop replaces the stop budget the definition gives the server, and zero keeps it. An install
// or removal of the folder's service under way in any process writes the definition itself, so the rewrite then leaves it alone.
func rewrite(ctx context.Context, unit Unit, dir, program string, stop time.Duration) (bool, error) {
	switch {
	case !unit.Owned:
		return false, ErrForeign
	case IDOf(unit.Program) != IDOf(program):
		return false, &OtherInstall{Said: unit.Said(), Program: unit.Program}
	case unit.File == "":
		return false, nil
	case !unit.rewritable():
		return false, elsewhere(unit)
	}
	// A definition that starts the program through a link keeps the link while it leads to the same program.
	if folded(unit.Program) == folded(program) {
		program = unit.Program
	} else {
		program = launchPath(program)
	}
	if !fsx.Executable(program) {
		return false, refused(ServiceUnsupported, "The icebath program "+program+" cannot be run, so the service definition "+unit.File+
			" was kept as it is.")
	}
	at := fsx.Resolved(filepath.Clean(dir))
	s := shape{search: unit.search, boot: unit.Lingers && !unit.Manual, manual: unit.Manual, off: !unit.Enabled && !unit.Manual,
		refresh: true, startup: unit.Scope == StartupScope, stop: cmp.Or(stop, unit.grace, defaultStop)}
	// The definition is compared first without the lock, against what UnitOf already found, so a start that finds it written the way
	// this build writes it does not take the lock. A refusal from the check is one that the rewrite would also return, because the
	// rewrite begins with the same reads. A difference is evaluated again under the lock. An install or removal that another process
	// runs keeps that lock, and the rewrite then leaves the definition to that process.
	checked := s
	checked.check, checked.seen = true, unit
	if _, lines, err := enroll(ctx, at, program, checked); err != nil || len(lines) == 0 {
		return false, err
	}
	release, free, err := fsx.TryLock(filepath.Join(dir, definitionLock))
	switch {
	case err != nil:
		return false, refused(ServiceCommandFailed, "The service definition of "+dir+" could not be locked for its rewrite: "+err.Error()+".")
	case !free:
		return false, nil
	}
	defer release()
	unitChanges.Add(1)
	_, lines, err := enroll(ctx, at, program, s)
	if err != nil {
		return false, err
	}
	// enroll says nothing for a definition that already reads as this build writes it, and names every file it wrote otherwise.
	return len(lines) > 0, nil
}

// Remove stops the service, turns it off and deletes the definition icebath wrote. It refuses a definition icebath did not write, and
// waits for an install or removal of the same settings folder under way in another process.
func (u Unit) Remove(ctx context.Context) ([]string, error) {
	if !u.Owned {
		return nil, refused(ServiceForeign, capital(u.Said())+" was not written by icebath. Remove it where it is defined.")
	}
	if u.Folder != "" {
		release, err := defining(ctx, u.Folder)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	unitChanges.Add(1)
	return u.remove(ctx)
}

// unitName returns the base name of the service definition for dir: icebath for the account's default settings folder, else icebath
// with a short hash of the folder, so two folders never share a definition.
func unitName(dir string) string {
	account, _ := os.UserHomeDir()
	if def, ok := folderOf(func(string) string { return "" }, account); ok && folded(def) == folded(dir) {
		return "icebath"
	}
	sum := sha256.Sum256([]byte(folded(dir)))
	return "icebath-" + hex.EncodeToString(sum[:4])
}

// serves reports whether a service command line starts the icebath program, which runs the icebath server. The program takes no
// arguments, so a command line that passes some still serves, and arguments keeps them for the report.
func serves(argv []string) bool {
	return len(argv) > 0 && strings.TrimSuffix(strings.ToLower(filepath.Base(argv[0])), ".exe") == "icebath"
}

// arguments returns the words a service command line passes the icebath program after its path, which the program ignores, or nil when
// it passes none.
func arguments(argv []string) []string {
	if len(argv) < 2 {
		return nil
	}
	return append([]string(nil), argv[1:]...)
}

// argued says that the definition passes the icebath program arguments, which it ignores, and how to be rid of them, or "" when it
// passes none. An install rewrites a definition icebath wrote without them.
func (u Unit) argued() string {
	if len(u.Arguments) == 0 {
		return ""
	}
	said := capital(u.Said()) + " starts icebath with the arguments " + strings.Join(u.Arguments, " ") + ", which icebath ignores, " +
		"since it takes none."
	if u.Owned {
		return said + " Install the service again to rewrite it."
	}
	return said + " Change it where it is defined, since icebath did not write it."
}

// folderOf returns the settings folder an icebath serves when it starts with getenv as its environment under the account whose home
// folder is account, or false when that cannot be told.
func folderOf(getenv func(string) string, account string) (string, bool) {
	config := ""
	switch runtime.GOOS {
	case "windows":
		if config = getenv("APPDATA"); !filepath.IsAbs(config) && account != "" {
			config = filepath.Join(account, "AppData", "Roaming")
		}
	case "darwin":
		if account != "" {
			config = filepath.Join(account, "Library", "Application Support")
		}
	default:
		if config = getenv("XDG_CONFIG_HOME"); !filepath.IsAbs(config) && account != "" {
			config = filepath.Join(account, ".config")
		}
	}
	if !filepath.IsAbs(config) {
		config = ""
	}
	resolved, err := home.Resolve(home.Facts{Getenv: getenv, User: account, Config: config, Windows: runtime.GOOS == "windows", UID: -1,
		OwnerUID: -1, OwnerGID: -1})
	if err != nil || resolved.Root == "" {
		return "", false
	}
	return resolved.Root, true
}

// readDefinition reads a service definition or environment file of at most definitionMost bytes, refusing anything that is not a
// regular file so a FIFO in its place cannot stall the caller.
func readDefinition(path string) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	return readStated(path, info)
}

// readStated is readDefinition for a file whose information info was just read from path, following links.
func readStated(path string, info os.FileInfo) ([]byte, bool) {
	if !info.Mode().IsRegular() || info.Size() > definitionMost {
		return nil, false
	}
	data, err := os.ReadFile(path)
	return data, err == nil && len(data) <= definitionMost
}

// managerError joins a failed service manager command and its output into one sentence.
func managerError(argv []string, out []byte, err error) error {
	text := strings.TrimSpace(string(out))
	if first, _, _ := strings.Cut(text, "\n"); first != "" {
		text = strings.TrimSpace(first)
	} else {
		text = err.Error()
	}
	return refused(ServiceCommandFailed, "The command "+strings.Join(argv, " ")+" failed: "+strings.TrimRight(text, ".")+".")
}

// pause waits for d or until ctx ends, which it reports.
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
