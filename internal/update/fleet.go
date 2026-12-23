package update

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/install"
	updatesconfig "github.com/lotekrelay/icebath/v2/internal/update/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Member states reported by Fleet.
const (
	// Runs the build installed on disk.
	Fresh = "current"
	// Runs an older build than the one installed on disk.
	Behind = "stale"
	// Belongs to another installation, so this one's updates never restart it.
	External = "external"
)

// containsWait bounds the git ancestry probe that decides whether a build carries an update's commit.
const containsWait = 10 * time.Second

// Member is one live icebath process and the build it runs.
type Member struct {
	install.Process
	// State is Fresh, Behind, or External.
	State string
	// Self is true for this process.
	Self bool
}

// serves reports whether running carries the build target: the same commit, or for a source checkout a later commit that contains
// target's commit, such as a hotfix carried on top of it. An unknown answer is false, because it is no evidence that running serves the
// update. Without commits on both sides the versions must match. checkout returns the installation's source checkout, and serves calls
// it only when the commits differ. A probe that ctx ends answers false, so a caller that acts on false checks ctx first.
func serves(ctx context.Context, running, target install.Build, checkout func() string) bool {
	switch {
	case running.Commit != "" && target.Commit != "":
		if sameCommit(running.Commit, target.Commit) {
			return running.Version == target.Version || !running.Modified && !target.Modified
		}
		root := checkout()
		if root == "" {
			return false
		}
		return contained(ctx, root, target.Commit, running.Commit)
	case running.Commit == "" && target.Commit == "":
		return running.Version != "" && running.Version == target.Version
	}
	return false
}

// sameCommit reports whether two commit names agree, allowing one to be an abbreviation of the other as an install stamp may record.
func sameCommit(a, b string) bool {
	if len(a) < 7 || len(b) < 7 {
		return a == b
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// contained reports whether commit is an ancestor of (or equal to) head in the checkout. The probe never asks a partial clone's
// promisor remote for a missing commit: a commit the checkout lacks is not contained, and fetching it on demand would download its whole
// history.
func contained(ctx context.Context, checkout, commit, head string) bool {
	ctx, cancel := context.WithTimeout(ctx, containsWait)
	defer cancel()
	env := gitEnv()
	env["GIT_NO_LAZY_FETCH"] = "1"
	result, err := git.Run(ctx, checkout, env, containsWait, nil, "merge-base", "--is-ancestor", commit, head)
	return err == nil && result.Code == 0
}

// installed reads the build from the installed binary at program, and reports false when it cannot read it.
func installed(program string) (install.Build, bool) {
	if program == "" {
		return install.Build{}, false
	}
	b, err := install.Read(program)
	return b, err == nil
}

// Fleet returns every live icebath process and whether it runs the build installed on disk, with that build when it can be read.
func (u *Updater) Fleet() ([]Member, install.Build, bool) {
	disk, known := installed(install.Program())
	return u.members(context.Background(), disk, known), disk, known
}

// members returns every live icebath process and whether it runs disk, the build installed on disk when known. This installation's
// source checkout is looked up once, and only for a process on another commit.
func (u *Updater) members(ctx context.Context, disk install.Build, known bool) []Member {
	id := install.ID()
	checkout := sync.OnceValue(func() string { return install.Source(ctx) })
	var out []Member
	for _, p := range install.Processes() {
		m := Member{Process: p, Self: p.PID == os.Getpid()}
		switch {
		case p.Install != id:
			m.State = External
		case !known || serves(ctx, p.Build, disk, checkout):
			m.State = Fresh
		default:
			m.State = Behind
		}
		out = append(out, m)
	}
	return out
}

// staleSaid describes the processes of this installation that still run an older build than the one installed on disk.
func (u *Updater) staleSaid() []string {
	members, disk, known := u.Fleet()
	if !known {
		return nil
	}
	var out []string
	for _, m := range members {
		if m.State != Behind || m.Purpose != install.Server {
			continue
		}
		said := processSaid(m.Process) + " runs " + m.Build.Shown() + " instead of " + disk.Shown() + "."
		if m.Supervisor.Kind != "" {
			said += " Run /update restart to restart it under " + m.Supervisor.Said() + "."
		} else {
			said += " Restart it by hand to run the new version."
		}
		out = append(out, said)
	}
	return out
}

// Restart restarts every service-managed server of this installation that still runs an older build than the one installed on disk,
// waits for each to come back on that build, and names the servers and windows someone has to restart by hand. tell receives each line
// as it happens.
func (u *Updater) Restart(ctx context.Context, tell func(string)) ([]string, error) {
	return u.RestartAsked(ctx, tell, Asker{})
}

// RestartAsked is Restart for a command that came from the chat ask: when it restarts this server, the chat is told once icebath is
// back on the installed build.
func (u *Updater) RestartAsked(ctx context.Context, tell func(string), ask Asker) ([]string, error) {
	id, in := install.ID(), install.Current()
	disk, known := installed(in.Program)
	if !known {
		return nil, fmt.Errorf("The installed binary at %s cannot be read, so icebath cannot tell which servers run an older build.",
			cmp.Or(in.Program, "its install location"))
	}
	release, other, err := lockUpdate(id, u.holding("restarting servers on "+disk.Shown()))
	if err != nil {
		return nil, err
	}
	if other != nil {
		return nil, &refused{Code: "running", Words: "Another update is already running: " + other.said()}
	}
	defer release()
	var lines []string
	say := func(line string) {
		lines = append(lines, line)
		if tell != nil {
			tell(line)
		}
	}
	// The service of this settings folder gets the definition the installed program needs even while it is stopped, so its next start
	// at sign-in or boot runs the new program with it.
	if line, err := u.refreshFolder(ctx, in.Program); err != nil {
		say(err.Error() + " The next update or /update restart tries again.")
	} else if line != "" {
		say(line)
	}
	told := len(lines)
	members, _, _ := u.Fleet()
	var self *Member
	for i, m := range members {
		if m.State != Behind {
			continue
		}
		if m.Self {
			self = &members[i]
			continue
		}
		if m.Purpose == install.Embedded {
			say(strs.Capital(processSaid(m.Process)) + " runs " + m.Build.Shown() + ", the icebath it was built with, which no update of " +
				"this installation changes. Whoever runs it restarts it on a newer build of that program.")
			continue
		}
		if m.Purpose != install.Server {
			say(strs.Capital(processSaid(m.Process)) + " runs " + m.Build.Shown() + ". Restart it to run " + disk.Shown() + ".")
			continue
		}
		if m.Supervisor.Kind == "" {
			say(processSaid(m.Process) + " was started by hand and runs " + m.Build.Shown() + ". Restart it to run " + disk.Shown() + ".")
			continue
		}
		if line, err := u.refresh(ctx, m.Supervisor, in.Program); err != nil {
			say(err.Error() + " The next update or /update restart tries again.")
		} else if line != "" {
			say(line)
		}
		if drift := u.drifted(ctx, m.Supervisor, in); drift != "" {
			say(drift)
			continue
		}
		since := time.Now()
		if err := u.restartOther(ctx, m.Process, disk, in.Checkout); err != nil {
			say(fmt.Sprintf("Failed to restart %s (%v). Run: %s", processSaid(m.Process), err, restartCommand(m.Supervisor)))
			continue
		}
		if cameBack(ctx, id, m.Supervisor, disk, since, in.Checkout) {
			say("Restarted " + processSaid(m.Process) + " under " + m.Supervisor.Said() + " on " + disk.Shown() + ".")
			continue
		}
		say(fmt.Sprintf("Asked %s to restart %s, but %s was not detected running. Run: %s", m.Supervisor.Said(), processSaid(m.Process),
			disk.Shown(), restartCommand(m.Supervisor)))
	}
	if self != nil {
		switch {
		case self.Purpose == install.Server && self.Supervisor.Kind != "":
			if line, err := u.refresh(ctx, self.Supervisor, in.Program); err != nil {
				say(err.Error() + " The next update or /update restart tries again.")
			} else if line != "" {
				say(line)
			}
			if drift := u.drifted(ctx, self.Supervisor, in); drift != "" {
				say(drift)
				break
			}
			say("Restarting this server on " + disk.Shown() + " via " + self.Supervisor.Said() + "...")
			u.restartSelf(self.Supervisor, "", false, ask, disk)
		default:
			say("This " + purposeSaid(self.Purpose) + " runs " + self.Build.Shown() + ". Restart it to run " + disk.Shown() + ".")
		}
	}
	if len(lines) == told {
		say("Every icebath server of this installation runs " + disk.Shown() + ".")
	}
	u.settleFleet(ctx, func() (install.Build, bool) { return disk, true })
	return lines, nil
}

// settleFleet discharges the restart obligation that the newest update receipt records, once no server in this installation runs an
// older build than the installed one, which disk reads from the binary. When that receipt does not owe a restart, settleFleet returns
// before it reads the binary or compares any process.
func (u *Updater) settleFleet(ctx context.Context, disk func() (install.Build, bool)) {
	receipts := readReceipts(u.receipts(), install.ID())
	if len(receipts) == 0 || receipts[0].To == nil || !owesRestart(receipts[0]) {
		return
	}
	built, known := disk()
	if !known {
		return
	}
	for _, m := range u.members(ctx, built, true) {
		if m.State == Behind && m.Purpose == install.Server && !m.Self {
			return
		}
	}
	if !serves(ctx, built, *receipts[0].To, func() string { return install.Source(ctx) }) || ctx.Err() != nil {
		return
	}
	u.amend(receipts[0].ID, dischargeRestart)
}

// restartStep reports whether f is a restart follow-up or action.
func restartStep(f Followup) bool {
	return f.Step == StepRestart
}

// owesRestart reports whether dischargeRestart would change r.
func owesRestart(r Receipt) bool {
	return slices.ContainsFunc(r.Followups, restartStep) || slices.ContainsFunc(r.Actions, restartStep) ||
		r.Outcome == Partial && len(r.Followups) == 0 && len(r.Actions) == 0
}

// dischargeRestart drops the restart follow-ups and actions of r, and turns a partial outcome into a success when nothing else is left.
func dischargeRestart(r *Receipt) {
	r.Followups = slices.DeleteFunc(r.Followups, restartStep)
	r.Actions = slices.DeleteFunc(r.Actions, restartStep)
	if r.Outcome == Partial && len(r.Followups) == 0 && len(r.Actions) == 0 {
		r.Outcome = Success
	}
}

// restartSelf restarts this server under its supervisor sup once the work in progress finishes, as an update restart, or at once when now
// is set (a forced update). The restart marks the coming stop as a planned restart just before it begins, and a short grace lets the reply
// that announced it reach the person who asked. update names the receipt that records a failure, if any. The chat ask, if the command
// came from one, is told once icebath is back on onto.
func (u *Updater) restartSelf(sup install.Supervisor, update string, now bool, ask Asker, onto install.Build) {
	notice := "✅ icebath restarted on " + onto.Shown() + ". Your session continues."
	if _, err := u.RestartServer(u.ctx, askedRestart(update, now, ask, notice)); err != nil {
		u.note(cmp.Or(update, "restart"), "Failed to restart server automatically under "+sup.Said()+": "+err.Error())
	}
}

// restartOwn asks the service manager of this process to restart it. Under a Windows Task launcher, from the scheduler or the Startup
// folder, the restart goes through the daemon's restart handed over by the kernel, which leaves the launcher's restart mark.
func (u *Updater) restartOwn(sup install.Supervisor) error {
	if sup.Kind != install.Task {
		return restart(context.Background(), sup, true, u.elevate)
	}
	u.mu.Lock()
	task := u.task
	u.mu.Unlock()
	if task == nil {
		return errors.New("This server runs under a scheduled task, but no task restart is available in this process.")
	}
	_, _, err := task(context.Background())
	return err
}

// Restarting hands over what marks the coming process stop as a planned restart, so chats with live work hear that icebath is
// restarting rather than stopping.
func (u *Updater) Restarting(mark func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restarting = mark
}

// elevate wraps argv using the configured sudo helper, or defaults to sudo -n.
func (u *Updater) elevate(ctx context.Context, argv []string) ([]string, string, error) {
	if u.sudo == nil {
		return append([]string{"sudo", "-n"}, argv[1:]...), "", nil
	}
	return u.sudo(ctx, u.config, argv)
}

// drifted returns why a supervised server is left running: its service definition launches another program than the one this update
// installed, so a restart would boot that program again while the update reported success. It returns empty when the definition runs
// this installation's program or cannot be read, and the server then restarts as before.
func (u *Updater) drifted(ctx context.Context, sup install.Supervisor, in install.Install) string {
	program := launched(ctx, sup)
	if program == "" || in.Program == "" {
		return ""
	}
	if samePath(program, in.Program) || !strings.Contains(strings.ToLower(filepath.Base(program)), "icebath") {
		return ""
	}
	return fmt.Sprintf("%s launches %s, not the updated %s, so restarting it would not run the new version and it was left running. "+
		"Point its service definition at %s and restart it: %s", strs.Capital(sup.Said()), program, in.Program,
		in.Program, restartCommand(sup))
}

// Defining hands over the daemon of this server's settings folder, which rewrites the service definitions with the stop budget of this
// server's settings.
func (u *Updater) Defining(d *install.Daemon) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.daemon = d
}

// definer returns the daemon handed over by the kernel, or nil.
func (u *Updater) definer() *install.Daemon {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.daemon
}

// refresh rewrites the service definition of sup when icebath wrote it and this build writes it differently, before the server under
// sup restarts: a service manager starts a server from the definition it holds, so a definition left from the previous release would
// start the new program with the old program path, arguments and environment. It returns a line saying what it rewrote, and a failure that the
// caller records as a follow-up. A definition icebath did not write is left alone, and one that starts another installation is left
// alone with a line that says so.
func (u *Updater) refresh(ctx context.Context, sup install.Supervisor, program string) (string, error) {
	var changed bool
	var err error
	if d := u.definer(); d != nil {
		changed, err = d.Refresh(ctx, sup, program)
	} else {
		changed, err = install.Refresh(ctx, sup, program)
	}
	if other, ok := errors.AsType[*install.OtherInstall](err); ok {
		return other.Error(), nil
	}
	switch {
	case errors.Is(err, install.ErrForeign):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("The service definition of %s could not be refreshed: %s", sup.Said(), strs.Full(err.Error()))
	case changed:
		return "Rewrote the service definition of " + sup.Said() + " for " + program + ".", nil
	}
	return "", nil
}

// refreshFolder rewrites the service definition icebath wrote for this server's settings folder when program needs another one, whether
// or not the server runs, so a service that is installed but stopped starts program with the new definition at the next sign-in or boot.
// It returns a line saying what it rewrote, or that it left alone a definition that starts another installation, and a failure the
// caller records as a follow-up.
func (u *Updater) refreshFolder(ctx context.Context, program string) (string, error) {
	var sup install.Supervisor
	var changed bool
	var err error
	if d := u.definer(); d != nil {
		sup, changed, err = d.RefreshFolder(ctx, program)
	} else {
		sup, changed, err = install.RefreshFolder(ctx, u.config.Dir(), program)
	}
	if other, ok := errors.AsType[*install.OtherInstall](err); ok {
		return other.Error(), nil
	}
	switch {
	case errors.Is(err, install.ErrForeign):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("The service definition of %s could not be refreshed: %s", u.config.Dir(), strs.Full(err.Error()))
	case changed:
		return "Rewrote the service definition of " + sup.Said() + " for " + program + ".", nil
	}
	return "", nil
}

// ownDefinition settles what a server owes once it has started on the installed build. It discharges the restart obligation of the
// latest update when it was the last server still on an older build, which a server that restarted itself once its work finished
// leaves to its new run. It rewrites the service definition icebath wrote for its settings folder when this build writes it
// differently: an update rewrites definitions with the build it ran in, so a definition only this build writes takes effect here. A
// server started by hand, or under a definition icebath did not write, leaves the definition alone.
func (u *Updater) ownDefinition(ctx context.Context) {
	here := u.presence()
	if ctx.Err() != nil || here == nil || here.Self().Purpose != install.Server {
		return
	}
	program := install.Program()
	u.settleFleet(ctx, func() (install.Build, bool) { return installed(program) })
	if ctx.Err() != nil || here.Self().Supervisor.Kind == "" {
		return
	}
	line, err := u.refreshFolder(ctx, program)
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("The service definition of this server could not be rewritten for this build")
	case line != "":
		log.Info().Msg(line)
	}
}

// restartOther restarts the server p under its service manager, to come back on built. A server a Windows Task launcher runs is
// restarted through its launcher.
func (u *Updater) restartOther(ctx context.Context, p install.Process, built install.Build, checkout string) error {
	if p.Supervisor.Kind == install.Task {
		return u.restartTask(ctx, p, built, checkout)
	}
	return restart(ctx, p.Supervisor, false, u.elevate)
}

// launcherBack is how long a Task launcher gets to start its server again after the server left the restart mark and exited, before
// the scheduler is asked to start the task again.
const launcherBack = 15 * time.Second

// restartTask restarts a server a Windows Task launcher runs, from the task scheduler or the Startup folder. A task has no restart of
// its own, so the server leaves the launcher's restart mark and is asked to stop once its active work is done, and the launcher starts
// it again at once. A launcher that had ended meanwhile is started again through the scheduler; a Startup folder entry has no start of
// its own, so its server then waits for the next sign-in.
func (u *Updater) restartTask(ctx context.Context, p install.Process, built install.Build, checkout string) error {
	unit, has, err := install.UnitOf(ctx, p.Settings)
	if refusal, ok := errors.AsType[*install.Refusal](err); err != nil && (!ok || !has || refusal.Conflict) {
		return err
	}
	if !has || unit.Kind != install.Task || unit.Name != p.Supervisor.Name {
		return fmt.Errorf("The launcher %s that runs icebath server %d was not found.", p.Supervisor.Name, p.PID)
	}
	here := u.presence()
	if here == nil {
		return errors.New("This icebath process is not in the process registry, so it cannot ask another server to restart.")
	}
	undo, err := install.MarkRestart(p.Settings)
	if err != nil {
		return err
	}
	words := "icebath was updated, so this server restarts on the new version."
	asked, err := here.Asking(install.Ask{Reason: install.Restarting, Settings: p.Settings, Want: install.Spare,
		Wants: map[int]install.Want{p.PID: install.End}, Until: time.Now().Add(u.config.GetDuration(updatesconfig.Drain)),
		Coming: "icebath was updated, so this server restarts on the new version once its active work finishes."})
	if err != nil {
		undo()
		return err
	}
	defer asked.Close()
	asked.Wait(ctx)
	since := time.Now()
	if err := asked.Go(words); err != nil {
		undo()
		return err
	}
	if !p.Exited(ctx, endGrace) {
		undo()
		return fmt.Errorf("icebath server %d did not stop within %s.", p.PID, strs.Span(endGrace))
	}
	if cameBackWithin(ctx, install.ID(), p.Supervisor, built, since, checkout, launcherBack) {
		return nil
	}
	if unit.Scope == install.StartupScope {
		return fmt.Errorf("The launcher of %s did not start icebath server again. It starts at the next sign-in.", unit.Said())
	}
	return unit.Start(ctx)
}

// pause sleeps for d, or returns the context's error once it ends first.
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
