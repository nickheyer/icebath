//go:build windows

package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// oemCodePage asks Windows to decode text in the console's code page, which is what schtasks writes into a pipe.
const oemCodePage = 1

// launcherName is the script, inside the settings folder, the scheduled task runs to start the server without a console window.
const launcherName = `service\server.vbs`

// Restart rule of a launcher the task scheduler does not run: a failed server is started again after failureWait, at most failuresMost
// times in a row, as the task's own restart rule does.
const (
	failureWait  = time.Minute
	failuresMost = 999
)

// logonDelay is how long after sign-in the task starts the server, so the desktop shell and the network are up first.
const logonDelay = "PT30S"

// launcher returns the VBScript executed by the scheduled task or Startup folder entry. Running under the Windows script host hides the
// console window at sign-in and propagates the server's exit status to Task Scheduler. Each iteration runs a fresh one-shot child
// invocation from disk so a rewritten server.vbs takes effect on restart without terminating the scheduled task's outer process, while
// a Startup folder restart replaces the outer script host too. A stop marker file makes the launcher exit with status 0 even after
// forced termination so neither the launcher nor Task Scheduler respawns a deliberately stopped server.
func launcher(dir, exe, task string) string {
	double := func(value string) string { return strings.ReplaceAll(value, `"`, `""`) }
	mark := double(filepath.Join(dir, restartMark))
	stop := double(filepath.Join(dir, stopMark))
	return "' " + ownedMark + ". Installing the service again rewrites this file.\r\n" +
		"Option Explicit\r\n" +
		"Dim shell, env, files, code, mode, failures\r\n" +
		"Set shell = CreateObject(\"WScript.Shell\")\r\n" +
		"Set files = CreateObject(\"Scripting.FileSystemObject\")\r\n" +
		"mode = \"\"\r\n" +
		"If WScript.Arguments.Count > 0 Then mode = WScript.Arguments(0)\r\n" +
		"Set env = shell.Environment(\"PROCESS\")\r\n" +
		"env(\"ICEBATH_HOME\") = \"" + double(dir) + "\"\r\n" +
		"env(\"" + TaskVariable + "\") = \"" + double(task) + "\"\r\n" +
		"If mode = \"once\" Or mode = \"startup-once\" Then\r\n" +
		"  If mode = \"startup-once\" Then\r\n" +
		"    env(\"" + LaunchVariable + "\") = \"" + launchStartup + "\"\r\n" +
		"  Else\r\n" +
		"    env(\"" + LaunchVariable + "\") = \"\"\r\n" +
		"  End If\r\n" +
		"  code = shell.Run(\"\"\"" + double(exe) + "\"\"\", 0, True)\r\n" +
		"  If code = " + strconv.Itoa(HeldExit) + " Then code = 0\r\n" +
		"  WScript.Quit code\r\n" +
		"End If\r\n" +
		"If files.FileExists(\"" + stop + "\") Then files.DeleteFile \"" + stop + "\", True\r\n" +
		"failures = 0\r\n" +
		"Do\r\n" +
		"  If files.FileExists(\"" + stop + "\") Then\r\n" +
		"    files.DeleteFile \"" + stop + "\", True\r\n" +
		"    If files.FileExists(\"" + mark + "\") Then files.DeleteFile \"" + mark + "\", True\r\n" +
		"    WScript.Quit 0\r\n" +
		"  End If\r\n" +
		"  If files.FileExists(\"" + mark + "\") Then files.DeleteFile \"" + mark + "\", True\r\n" +
		"  If Not files.FileExists(WScript.ScriptFullName) Then WScript.Quit 0\r\n" +
		"  If mode = \"" + launchStartup + "\" Then\r\n" +
		"    code = shell.Run(\"\"\"\" & WScript.FullName & \"\"\" //B //Nologo \"\"\" & WScript.ScriptFullName & \"\"\" startup-once\", 0, True)\r\n" +
		"  Else\r\n" +
		"    code = shell.Run(\"\"\"\" & WScript.FullName & \"\"\" //B //Nologo \"\"\" & WScript.ScriptFullName & \"\"\" once\", 0, True)\r\n" +
		"  End If\r\n" +
		"  If files.FileExists(\"" + stop + "\") Then\r\n" +
		"    files.DeleteFile \"" + stop + "\", True\r\n" +
		"    If files.FileExists(\"" + mark + "\") Then files.DeleteFile \"" + mark + "\", True\r\n" +
		"    WScript.Quit 0\r\n" +
		"  End If\r\n" +
		"  If files.FileExists(\"" + mark + "\") Then\r\n" +
		"    files.DeleteFile \"" + mark + "\", True\r\n" +
		"    If mode = \"" + launchStartup + "\" And files.FileExists(WScript.ScriptFullName) Then\r\n" +
		"      shell.Run \"\"\"\" & WScript.FullName & \"\"\" //B //Nologo \"\"\" & WScript.ScriptFullName & \"\"\" " + launchStartup + "\", 0, False\r\n" +
		"      WScript.Quit 0\r\n" +
		"    End If\r\n" +
		"    failures = 0\r\n" +
		"  ElseIf code <> 0 And mode = \"" + launchStartup + "\" And failures < " + strconv.Itoa(failuresMost) + " Then\r\n" +
		"    failures = failures + 1\r\n" +
		"    WScript.Sleep " + strconv.Itoa(int(failureWait/time.Millisecond)) + "\r\n" +
		"  Else\r\n" +
		"    Exit Do\r\n" +
		"  End If\r\n" +
		"Loop\r\n" +
		"WScript.Quit code\r\n"
}

// Patterns reading the settings folder, the program and the task name back out of a launcher icebath wrote.
var (
	launcherFolder  = lazyRegexp(`(?m)^env\("ICEBATH_HOME"\) = "([^"\r\n]*)"\r?$`)
	launcherProgram = lazyRegexp(`(?m)^  code = shell\.Run\("""([^"\r\n]*)""", 0, True\)\r?$`)
	launcherTask    = lazyRegexp(`(?m)^env\("` + TaskVariable + `"\) = "([^"\r\n]*)"\r?$`)
)

// startupEntry returns the file, in the account's Startup folder, that runs the launcher of dir at sign-in when Windows refused the
// scheduled task.
func startupEntry(task string) (string, bool) {
	folder, err := windows.KnownFolderPath(windows.FOLDERID_Startup, 0)
	if err != nil || folder == "" {
		return "", false
	}
	return filepath.Join(folder, task+".vbs"), true
}

// startupScript returns the Startup folder entry: it starts the launcher hidden and returns, and quits quietly when the launcher is
// gone, so a leftover entry does not fail at every sign-in.
func startupScript(dir string) string {
	double := func(value string) string { return strings.ReplaceAll(value, `"`, `""`) }
	script := double(filepath.Join(dir, launcherName))
	return "' " + ownedMark + ". Installing the service again rewrites this file.\r\n" +
		"Option Explicit\r\n" +
		"Dim files, shell\r\n" +
		"Set files = CreateObject(\"Scripting.FileSystemObject\")\r\n" +
		"If Not files.FileExists(\"" + script + "\") Then WScript.Quit 0\r\n" +
		"Set shell = CreateObject(\"WScript.Shell\")\r\n" +
		"shell.Run \"\"\"" + double(system32("wscript.exe")) + "\"\" //B //Nologo \"\"" + script + "\"\" " + launchStartup + "\", 0, False\r\n"
}

// startupScripted matches the launcher a Startup folder entry runs.
var startupScripted = lazyRegexp(`(?m)^If Not files\.FileExists\("([^"\r\n]*)"\) Then WScript\.Quit 0\r?$`)

// wide encodes text as UTF-16 with a byte order mark, which the script host and the task scheduler both need to read text outside
// the system code page.
func wide(text string) []byte {
	units := utf16.Encode([]rune(text))
	out := make([]byte, 2, 2+2*len(units))
	out[0], out[1] = 0xff, 0xfe
	for _, unit := range units {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

// narrow decodes text Windows wrote: UTF-16 behind a byte order mark, UTF-8 behind its mark, else the console code page.
func narrow(data []byte) string {
	switch {
	case len(data) >= 2 && data[0] == 0xff && data[1] == 0xfe:
		units := make([]uint16, 0, len(data)/2)
		for i := 2; i+1 < len(data); i += 2 {
			units = append(units, binary.LittleEndian.Uint16(data[i:]))
		}
		return string(utf16.Decode(units))
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		return string(data[3:])
	case len(data) == 0:
		return ""
	}
	size, err := windows.MultiByteToWideChar(oemCodePage, 0, &data[0], int32(len(data)), nil, 0)
	if err != nil || size <= 0 {
		return string(data)
	}
	units := make([]uint16, size)
	if _, err := windows.MultiByteToWideChar(oemCodePage, 0, &data[0], int32(len(data)), &units[0], size); err != nil {
		return string(data)
	}
	return string(utf16.Decode(units))
}

// system32 returns the path of a program Windows ships in its system folder, so a program of the same name earlier on the search
// path is never run in its place.
func system32(name string) string {
	folder, err := windows.GetSystemDirectory()
	if err != nil {
		return name
	}
	return filepath.Join(folder, name)
}

func serviceCommand(ctx context.Context, argv ...string) *exec.Cmd {
	return proc.Helper(ctx, nil, argv...)
}

// manage runs a Windows tool and returns its decoded output.
func manage(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	out, err := serviceCommand(ctx, argv...).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return narrow(out), errManagerWait
		}
		return narrow(out), managerError(argv, []byte(narrow(out)), err)
	}
	return narrow(out), nil
}

// errManagerWait reports a Windows tool that did not finish within managerWait, which a locked-down account's task scheduler does before
// it refuses.
var errManagerWait = &Refusal{Code: ServiceCommandFailed, Said: "The Windows task scheduler did not answer in time."}

// own returns the security identifier and the name of the account of this process.
func own() (sid, name string, err error) {
	owner, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", "", err
	}
	account, domain, _, err := owner.User.Sid.LookupAccount("")
	if err != nil {
		return owner.User.Sid.String(), "", nil
	}
	return owner.User.Sid.String(), domain + `\` + account, nil
}

// taskName returns the name of the scheduled task of dir. Task names are shared by every account of the computer, so the name carries
// the account's own name after the name the settings folder gives.
func taskName(dir string) string {
	_, account, err := own()
	if err != nil || account == "" {
		return unitName(dir)
	}
	if _, after, ok := strings.Cut(account, `\`); ok {
		account = after
	}
	account = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`\/:*?"<>|`, r) {
			return '_'
		}
		return r
	}, account)
	return unitName(dir) + " (" + account + ")"
}

// registered is the part of a scheduled task definition that says who runs what.
type registered struct {
	Description string `xml:"RegistrationInfo>Description"`
	Principals  []struct {
		ID       string `xml:"id,attr"`
		UserID   string `xml:"UserId"`
		GroupID  string `xml:"GroupId"`
		RunLevel string `xml:"RunLevel"`
	} `xml:"Principals>Principal"`
	Enabled string `xml:"Settings>Enabled"`
	// Logons are the sign-in triggers. A task without one runs only when started.
	Logons  []struct{} `xml:"Triggers>LogonTrigger"`
	Actions struct {
		Context string `xml:"Context,attr"`
		Exec    []struct {
			Command   string `xml:"Command"`
			Arguments string `xml:"Arguments"`
		} `xml:"Exec"`
	} `xml:"Actions"`
}

func units(ctx context.Context, dir string) ([]Unit, error) {
	dir = fsx.Resolved(filepath.Clean(dir))
	var out []Unit
	task, has, err := taskUnit(ctx, dir)
	if err != nil {
		return nil, err
	}
	if has {
		out = append(out, task)
	} else if entry, ok := startupUnit(dir); ok {
		out = append(out, entry)
	}
	return append(out, serviceUnits(dir)...), nil
}

// launched reads the launcher of dir icebath wrote and returns the settings folder, the program and the task name it names, and false
// when it is missing or is not the one icebath writes.
func launched(dir string) (folder, exe, task string, ok bool) {
	data, ok := readDefinition(filepath.Join(dir, launcherName))
	if !ok {
		return "", "", "", false
	}
	written := narrow(data)
	found, program, told := launcherFolder().FindStringSubmatch(written), launcherProgram().FindStringSubmatch(written),
		launcherTask().FindStringSubmatch(written)
	if found == nil || program == nil || told == nil || launcher(found[1], program[1], told[1]) != written {
		return "", "", "", false
	}
	return found[1], program[1], told[1], true
}

// runsUnder reports whether the server of dir runs under sup, from the process registry.
func runsUnder(dir string, sup Supervisor) bool {
	for _, process := range OfSettings(Processes(), dir) {
		if process.Purpose == Server && process.Supervisor.Kind == sup.Kind && process.Supervisor.Name == sup.Name {
			return true
		}
	}
	return false
}

// taskUnit finds the scheduled task of dir. The task is verified against the launcher icebath writes: one action that starts the
// Windows script host on the launcher of this folder, run as this account without elevation.
func taskUnit(ctx context.Context, dir string) (Unit, bool, error) {
	name := taskName(dir)
	unit := Unit{Supervisor: Supervisor{Kind: Task, Name: name}, File: filepath.Join(dir, launcherName), State: UnitStopped, loaded: true}
	unverified := func(why string) (Unit, bool, error) {
		return unit, true, refused(ServiceUnverified, "The scheduled task "+name+" is named like the icebath server task of this settings "+
			"folder, but "+why+". Delete it with schtasks /Delete /TN \""+name+"\", then install the service again.")
	}
	text, err := manage(ctx, system32("schtasks.exe"), "/Query", "/TN", name, "/XML")
	if err != nil {
		// schtasks fails the same way for a task that does not exist and for a scheduler it cannot reach, so the list of every task tells
		// the two apart. Only a well-formed row can name the task, as the scheduler prints other lines among them for broken entries.
		listed, listErr := manage(ctx, system32("schtasks.exe"), "/Query", "/FO", "CSV", "/NH")
		if listErr != nil {
			return unit, false, refused(ManagerUnavailable, "The Windows task scheduler did not answer about the icebath server task of this "+
				"settings folder. "+listErr.Error())
		}
		rows := csv.NewReader(strings.NewReader(listed))
		rows.FieldsPerRecord, rows.LazyQuotes = -1, true
		for {
			row, readErr := rows.Read()
			if errors.Is(readErr, io.EOF) {
				return unit, false, nil
			}
			if readErr == nil && len(row) == 3 && strings.EqualFold(strings.TrimLeft(row[0], `\`), name) {
				return unverified("its definition could not be read: " + strings.TrimRight(err.Error(), "."))
			}
		}
	}
	var task registered
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	if err := decoder.Decode(&task); err != nil {
		return unverified("its definition could not be read")
	}
	sid, account, err := own()
	if err != nil {
		return unverified("the account of this process could not be read")
	}
	if len(task.Principals) != 1 || len(task.Actions.Exec) != 1 || task.Principals[0].GroupID != "" || task.Principals[0].UserID == "" {
		return unverified("it does not run exactly one program as one account")
	}
	principal, action := task.Principals[0], task.Actions.Exec[0]
	if !strings.EqualFold(principal.UserID, sid) && !strings.EqualFold(principal.UserID, account) {
		unit.Account = principal.UserID
	}
	// The scheduler leaves out a setting that holds its default: no run level means least privilege, and no Enabled means on.
	if principal.RunLevel != "" && principal.RunLevel != "LeastPrivilege" || task.Actions.Context != principal.ID {
		return unverified("it runs with elevated rights")
	}
	unit.Enabled = (task.Enabled == "" || task.Enabled == "true") && len(task.Logons) > 0
	if host := strings.ToLower(action.Command); host != "wscript.exe" && host != strings.ToLower(system32("wscript.exe")) {
		return unverified("it runs " + action.Command + " instead of the Windows script host")
	}
	script, ok := strings.CutPrefix(action.Arguments, `//B //Nologo "`)
	if script, ok = strings.CutSuffix(script, `"`); !ok || folded(script) != folded(unit.File) {
		return unverified("it does not run the launcher " + unit.File)
	}
	folder, exe, told, ok := launched(dir)
	if !ok || told != name || folded(folder) != folded(dir) {
		return unverified("its launcher " + unit.File + " is missing or is not the one icebath writes")
	}
	unit.Folder, unit.Program, unit.Owned, unit.Manual = folder, exe, true, len(task.Logons) == 0
	if found := fingerprinted().FindStringSubmatch(task.Description); found != nil {
		unit.defined = found[1]
	}
	if runsUnder(dir, unit.Supervisor) {
		unit.State = UnitRunning
	}
	return unit, true, nil
}

// approvedKey is where Windows keeps which Startup folder entries the person turned off in the startup apps settings.
const approvedKey = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\StartupFolder`

// approved reports whether the person left the Startup folder entry named file turned on. Windows records a turned-off entry with the
// lowest bit of the value's first byte set.
func approved(file string) bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, approvedKey, registry.QUERY_VALUE)
	if err != nil {
		return true
	}
	defer key.Close()
	value, _, err := key.GetBinaryValue(file)
	return err != nil || len(value) == 0 || value[0]&1 == 0
}

// startupUnit finds the Startup folder entry of dir that icebath wrote when Windows refused the scheduled task.
func startupUnit(dir string) (Unit, bool) {
	dir = fsx.Resolved(filepath.Clean(dir))
	name := taskName(dir)
	entry, ok := startupEntry(name)
	if !ok {
		return Unit{}, false
	}
	data, ok := readDefinition(entry)
	if !ok {
		return Unit{}, false
	}
	written := narrow(data)
	target := startupScripted().FindStringSubmatch(written)
	if !strings.HasPrefix(written, "' "+ownedMark) || target == nil || folded(target[1]) != folded(filepath.Join(dir, launcherName)) ||
		written != startupScript(filepath.Dir(filepath.Dir(target[1]))) {
		return Unit{}, false
	}
	folder, exe, told, ok := launched(dir)
	if !ok || told != name || folded(folder) != folded(dir) {
		return Unit{}, false
	}
	unit := Unit{Supervisor: Supervisor{Kind: Task, Name: name, Scope: StartupScope}, File: entry, Program: exe, Folder: folder,
		Owned: true, Enabled: approved(filepath.Base(entry)), State: UnitStopped, loaded: true}
	if runsUnder(dir, unit.Supervisor) {
		unit.State = UnitRunning
	}
	return unit, true
}

// manager connects to the service manager with only the rights to list and open services, which an account without elevation has.
func manager() (*mgr.Mgr, error) {
	handle, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT|windows.SC_MANAGER_ENUMERATE_SERVICE)
	if err != nil {
		return nil, err
	}
	return &mgr.Mgr{Handle: handle}, nil
}

// open opens a Windows service with access.
func open(m *mgr.Mgr, name string, access uint32) (*mgr.Service, error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.OpenService(m.Handle, path, access)
	if err != nil {
		return nil, err
	}
	return &mgr.Service{Name: name, Handle: handle}, nil
}

// serviceAccount returns the profile folder of the account a Windows service runs as and, when that is not the account of this
// process, the account's name.
func serviceAccount(startName string) (profile, other string, ok bool) {
	if startName == "" || strings.EqualFold(startName, "LocalSystem") {
		startName = `NT AUTHORITY\SYSTEM`
	}
	sid, _, _, err := windows.LookupSID("", strings.TrimPrefix(startName, `.\`))
	if err != nil {
		return "", "", false
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\`+sid.String(),
		registry.QUERY_VALUE)
	if err != nil {
		return "", "", false
	}
	defer key.Close()
	path, _, err := key.GetStringValue("ProfileImagePath")
	if err != nil {
		return "", "", false
	}
	if mine, _, err := own(); err != nil || !strings.EqualFold(mine, sid.String()) {
		other = startName
	}
	return expanded(path), other, true
}

// serviceUnits finds the Windows services that run the icebath server for dir, from each service's command line, the environment the
// service manager gives it and the account it runs as.
func serviceUnits(dir string) []Unit {
	m, err := manager()
	if err != nil {
		return nil
	}
	defer m.Disconnect()
	names, err := m.ListServices()
	if err != nil {
		return nil
	}
	var out []Unit
	for _, name := range names {
		if unit, ok := serviceUnit(m, name, dir); ok {
			out = append(out, unit)
		}
	}
	return out
}

// serviceUnit returns the Windows service name when it runs the icebath server for dir. Only such a service is asked for its state, so
// a service that does not run the icebath server costs one look at its configuration.
func serviceUnit(m *mgr.Mgr, name, dir string) (Unit, bool) {
	service, err := open(m, name, windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return Unit{}, false
	}
	defer service.Close()
	config, err := service.Config()
	if err != nil {
		return Unit{}, false
	}
	argv, err := windows.DecomposeCommandLine(config.BinaryPathName)
	if err != nil || !serves(argv) {
		return Unit{}, false
	}
	profile, other, ok := serviceAccount(config.ServiceStartName)
	if !ok {
		return Unit{}, false
	}
	env := map[string]string{}
	if key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+name, registry.QUERY_VALUE); err == nil {
		pairs, _, _ := key.GetStringsValue("Environment")
		key.Close()
		for _, pair := range pairs {
			if variable, value, ok := strings.Cut(pair, "="); ok {
				env[strings.ToUpper(variable)] = value
			}
		}
	}
	folder, ok := folderOf(func(variable string) string { return env[strings.ToUpper(variable)] }, profile)
	if !ok || folded(folder) != folded(dir) {
		return Unit{}, false
	}
	unit := Unit{Supervisor: Supervisor{Kind: Service, Name: name}, Program: argv[0], Arguments: arguments(argv), Folder: folder,
		Account: other, State: UnitStopped, Enabled: config.StartType == mgr.StartAutomatic, Lingers: true, loaded: true}
	if status, err := service.Query(); err == nil {
		switch status.State {
		case svc.Running, svc.Paused, svc.PausePending:
			unit.State = UnitRunning
		case svc.StartPending, svc.ContinuePending:
			unit.State = UnitStarting
		case svc.StopPending:
			unit.State = UnitStopping
		}
	}
	return unit, true
}

// control opens a Windows service with access and hands it to act.
func (u Unit) control(access uint32, act func(*mgr.Service) error) error {
	m, err := manager()
	if err != nil {
		return refused(ServiceCommandFailed, "The Windows service manager could not be reached: "+err.Error()+".")
	}
	defer m.Disconnect()
	service, err := open(m, u.Name, access)
	if err != nil {
		return refused(ServiceCommandFailed, "The Windows service "+u.Name+" could not be opened: "+err.Error()+". Changing a service "+
			"usually needs an administrator.")
	}
	defer service.Close()
	if err := act(service); err != nil {
		return refused(ServiceCommandFailed, "The Windows service "+u.Name+" refused the request: "+err.Error()+".")
	}
	return nil
}

// unstartable refuses starting a Startup folder entry, which Windows runs only when the account signs in.
func (u Unit) unstartable() error {
	return refused(ServiceUnsupported, "Windows starts the icebath server from the Startup folder entry "+u.Name+" when you sign in, and "+
		"nothing can start it in between. Sign out and in again, or start the program icebath yourself.")
}

func (u Unit) start(ctx context.Context) error {
	switch {
	case u.Kind == Service:
		return u.control(windows.SERVICE_START, func(service *mgr.Service) error { return service.Start() })
	case u.Scope == StartupScope:
		return u.unstartable()
	case !u.Enabled && !u.Manual:
		return refused(ServiceDisabled, "The scheduled task "+u.Name+" is turned off, so Windows does not run it. Turn it on with "+
			"schtasks /Change /TN \""+u.Name+"\" /ENABLE.")
	}
	_, err := manage(ctx, system32("schtasks.exe"), "/Run", "/TN", u.Name)
	return err
}

func (u Unit) stop(ctx context.Context) error {
	switch {
	case u.Kind == Service:
		return u.control(windows.SERVICE_STOP, func(service *mgr.Service) error {
			_, err := service.Control(svc.Stop)
			return err
		})
	case u.State != UnitRunning, u.Scope == StartupScope:
		// A server a launcher runs is asked to stop through the process registry, and the Startup folder has no stop of its own.
		return nil
	}
	_, err := manage(ctx, system32("schtasks.exe"), "/End", "/TN", u.Name)
	return err
}

func (u Unit) restart(ctx context.Context) error {
	if u.Kind == Task && u.Scope == StartupScope {
		return u.unstartable()
	}
	if err := u.stop(ctx); err != nil {
		return err
	}
	if u.Kind != Service {
		return u.start(ctx)
	}
	// The service manager refuses a start while the service is still stopping, so the start waits for the stop to finish. It reports a
	// change of state only through an asynchronous procedure call to an alertable thread, which a goroutine cannot wait on, so the wait
	// looks again on a short timer, bounded by ctx.
	return u.control(windows.SERVICE_START|windows.SERVICE_QUERY_STATUS, func(service *mgr.Service) error {
		for {
			status, err := service.Query()
			if err != nil || status.State == svc.Stopped {
				return service.Start()
			}
			if err := pause(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
	})
}

// output returns nothing: neither a scheduled task nor a Windows service keeps what its program printed.
func (u Unit) output(context.Context) string {
	return ""
}

// rewritable reports whether enroll would write this very definition, which holds for the scheduled task or Startup folder entry of
// this account.
func (u Unit) rewritable() bool {
	return u.Kind == Task && u.Account == ""
}

func backend() (string, string) {
	return Task, ""
}

// remembered has nothing to say on Windows: the task scheduler and the Startup folder report every refusal when they are asked.
func remembered(string) []string {
	return nil
}

// blocked reports whether the task scheduler refused to register a task in a way a Startup folder entry gets around: access denied, in
// any of the languages schtasks answers in, or no answer in time.
var blocked = lazyRegexp(`(?i)access is denied|acceso denegado|accès refusé|zugriff verweigert|accesso negato|acesso negado|` +
	`přístup byl odepřen|отказано в доступе|拒绝访问|拒絕存取|アクセスが拒否されました|액세스가 거부되었습니다`)

// enroll writes the launcher and registers the task, or, where Windows refuses the task or would start it with administrator rights
// the account's desktop programs lack, writes the Startup folder entry instead. A refresh leaves a launcher and task that already read as this
// build writes them untouched, and keeps a Startup folder entry one.
func enroll(ctx context.Context, dir, exe string, s shape) (Unit, []string, error) {
	name := taskName(dir)
	unit := Unit{Supervisor: Supervisor{Kind: Task, Name: name}, File: filepath.Join(dir, launcherName), Program: exe, Folder: dir, Owned: true,
		State: UnitStopped, loaded: true}
	if strings.ContainsAny(dir+exe, "%\"\r\n") {
		return unit, nil, refused(ServiceUnsupported, "The settings folder or the icebath program has a percent sign or a quote in its path, "+
			"which the Windows script host would change. Move it to a path without them, then install the service again.")
	}
	sid, _, err := own()
	if err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The account of this process could not be read: "+err.Error()+".")
	}
	script := wide(launcher(dir, exe, name))
	written, _ := readDefinition(unit.File)
	same := bytes.Equal(written, script)
	elevates := taskElevates()
	if s.refresh && same && (s.startup || elevates) {
		if entry, ok := startupEntry(name); ok {
			if data, ok := readDefinition(entry); ok && bytes.Equal(data, wide(startupScript(dir))) {
				return unit, nil, nil
			}
		}
	}
	var escaped strings.Builder
	xml.EscapeText(&escaped, []byte(`//B //Nologo "`+unit.File+`"`))
	var host strings.Builder
	xml.EscapeText(&host, []byte(system32("wscript.exe")))
	// A task that runs only when started has no sign-in trigger. One that starts at sign-in waits a moment, so the desktop shell and the
	// network are up first.
	triggers := `<Triggers><LogonTrigger><Enabled>true</Enabled><UserId>` + sid + `</UserId><Delay>` + logonDelay + `</Delay>` +
		`</LogonTrigger></Triggers>`
	if s.manual {
		triggers = ""
	}
	// The task belongs to this account alone: it starts when this account signs in, runs in its desktop session without elevation, so
	// the account's desktop programs can reach the server, never stops for a time limit, and starts again a minute after a failed run. Its
	// description records a fingerprint of the rest of the definition, so a refresh tells the task this build registers from another.
	defined := func(description string) string {
		return `<?xml version="1.0" encoding="UTF-16"?>` + "\r\n" +
			`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` +
			`<RegistrationInfo><Description>` + description + `</Description></RegistrationInfo>` +
			triggers +
			`<Principals><Principal id="Author"><UserId>` + sid + `</UserId><LogonType>InteractiveToken</LogonType>` +
			`<RunLevel>LeastPrivilege</RunLevel></Principal></Principals>` +
			`<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>` +
			`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>` +
			`<AllowHardTerminate>true</AllowHardTerminate><StartWhenAvailable>true</StartWhenAvailable>` +
			`<RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>` +
			`<IdleSettings><StopOnIdleEnd>false</StopOnIdleEnd><RestartOnIdle>false</RestartOnIdle></IdleSettings>` +
			`<AllowStartOnDemand>true</AllowStartOnDemand><RunOnlyIfIdle>false</RunOnlyIfIdle><WakeToRun>false</WakeToRun>` +
			`<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>` +
			`<RestartOnFailure><Interval>PT1M</Interval><Count>` + strconv.Itoa(failuresMost) + `</Count></RestartOnFailure><Enabled>` +
			strconv.FormatBool(!s.off) + `</Enabled></Settings>` +
			`<Actions Context="Author"><Exec><Command>` + host.String() + `</Command><Arguments>` + escaped.String() +
			`</Arguments></Exec></Actions></Task>` + "\r\n"
	}
	described := "icebath server. " + ownedMark + "."
	print := fingerprint(defined(described))
	definition := defined(described + " Definition " + print + ".")
	if s.refresh && same && !s.startup && !elevates {
		// A check compares with the task UnitOf already read for the folder, so the scheduler is asked once.
		existing, has, err := s.seen, s.seen.Kind == Task, error(nil)
		if !s.check || !has {
			existing, has, err = taskUnit(ctx, dir)
		}
		if err == nil && has && existing.defined == print {
			return existing, nil, nil
		}
	}
	if s.check {
		return unit, differs(unit.File), nil
	}
	if err := os.MkdirAll(filepath.Dir(unit.File), 0o700); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The folder "+filepath.Dir(unit.File)+" could not be created: "+err.Error()+".")
	}
	if err := fsx.Write(unit.File, script, 0o600); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The launcher "+unit.File+" could not be written: "+err.Error()+".")
	}
	lines := []string{"Wrote " + unit.File + "."}
	switch {
	case elevates:
		return elevatedStartup(ctx, dir, unit, lines, s)
	case s.refresh && s.startup:
		// Windows refused the task when the service was installed, so the refresh keeps the Startup folder entry.
		return writeStartup(dir, unit, lines, func(entry string) string {
			return "Wrote the Startup folder entry " + entry + ", which starts the icebath server when you sign in."
		})
	}
	staged, err := os.CreateTemp("", "icebath-task-*.xml")
	if err != nil {
		return unit, lines, refused(ServiceCommandFailed, "The task definition could not be staged: "+err.Error()+".")
	}
	defer os.Remove(staged.Name())
	_, err = staged.Write(wide(definition))
	if closed := staged.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return unit, lines, refused(ServiceCommandFailed, "The task definition could not be staged: "+err.Error()+".")
	}
	if said, err := manage(ctx, system32("schtasks.exe"), "/Create", "/TN", name, "/XML", staged.Name(), "/F"); err != nil {
		// A scheduler that refuses access, answers nothing in time, or fails without a word is one a locked-down account gets.
		if !errors.Is(err, errManagerWait) && strings.TrimSpace(said) != "" && !blocked().MatchString(err.Error()) {
			os.Remove(unit.File)
			return unit, nil, refused(ServiceCommandFailed, err.Error()+" Windows refused to register the task. Fix the cause it names, then "+
				"install the service again.")
		}
		return startupFallback(ctx, dir, unit, lines, s, err)
	}
	unit.Supervisor.Scope, unit.defined = "", print
	lines = append(lines, removeStartup(name)...)
	switch {
	case s.manual:
		unit.Manual = true
		return unit, append(lines, "Registered the scheduled task "+name+", which runs the icebath server only when it is started, never at "+
			"sign-in."), nil
	case s.off:
		return unit, append(lines, "Registered the scheduled task "+name+" again and left it turned off, as it was."), nil
	}
	unit.Enabled = true
	return unit, append(lines, "Registered the scheduled task "+name+", which starts the icebath server when you sign in and keeps it "+
		"running while you are signed in."), nil
}

// startupFallback writes the Startup folder entry that runs the launcher at sign-in, after the task scheduler refused the task for
// why. A task that is still registered, as when Windows refused to replace it, keeps starting the server at sign-in, so no entry is
// written beside it. A service that starts only when asked has no Startup folder form.
func startupFallback(ctx context.Context, dir string, unit Unit, lines []string, s shape, why error) (Unit, []string, error) {
	reason := strings.TrimSuffix(why.Error(), ".")
	if s.manual {
		return unit, lines, refused(ServiceCommandFailed, reason+". Windows refused the scheduled task, and a service that runs only when "+
			"started has no other form, so nothing was registered. Ask for scheduled tasks to be allowed for this account, then install "+
			"the service again.")
	}
	if existing, has, err := taskUnit(ctx, dir); err == nil && has {
		return existing, append(lines, "Windows refused to replace the scheduled task "+existing.Name+" ("+reason+"), which is still "+
			"registered and starts the icebath server when you sign in, so no Startup folder entry was added beside it."), nil
	}
	return writeStartup(dir, unit, lines, func(entry string) string {
		return "Windows refused the scheduled task (" + reason + "), so the Startup folder entry " + entry + " starts the icebath server " +
			"when you sign in instead. It starts a failed server again itself, and nothing can start it between sign-ins."
	})
}

// elevatedStartup writes the Startup folder entry for an account whose sign-in task Windows would start with administrator rights its
// desktop programs lack, and deletes the task an earlier install registered, which would start such a server beside it. The desktop shell runs
// the entry with its own rights. A service that starts only when asked has no Startup folder form.
func elevatedStartup(ctx context.Context, dir string, unit Unit, lines []string, s shape) (Unit, []string, error) {
	if s.manual {
		return unit, lines, refused(ServiceUnsupported, elevatedReason+". A service that runs only when started has no other form, so nothing "+
			"was registered. Start the program icebath yourself when you need it, or use another account.")
	}
	if existing, has, err := taskUnit(ctx, dir); err == nil && has {
		if _, err := manage(ctx, system32("schtasks.exe"), "/Delete", "/TN", existing.Name, "/F"); err != nil {
			return unit, lines, refused(ServiceCommandFailed, elevatedReason+", and the scheduled task "+existing.Name+" an earlier install "+
				"registered could not be deleted: "+strings.TrimSuffix(err.Error(), ".")+". Delete it with schtasks /Delete /TN \""+existing.Name+
				"\" /F, then install the service again.")
		}
		lines = append(lines, "Deleted the scheduled task "+existing.Name+".")
	}
	return writeStartup(dir, unit, lines, func(entry string) string {
		return elevatedReason + ", so the Startup folder entry " + entry + " starts the icebath server with the rights of your desktop when " +
			"you sign in instead. It starts a failed server again itself, and nothing can start it between sign-ins."
	})
}

// writeStartup writes the Startup folder entry that runs the launcher of dir at sign-in, refusing a file icebath did not write, and
// adds what said returns for the entry to lines.
func writeStartup(dir string, unit Unit, lines []string, said func(entry string) string) (Unit, []string, error) {
	entry, ok := startupEntry(unit.Name)
	if !ok {
		return unit, lines, refused(ServiceCommandFailed, "The Startup folder of this account could not be found, so no Startup folder entry "+
			"was written. Ask for scheduled tasks to be allowed for this account, then install the service again.")
	}
	if data, ok := readDefinition(entry); ok && !strings.HasPrefix(narrow(data), "' "+ownedMark) {
		return unit, lines, refused(ServiceForeign, "The file "+entry+" exists and was not written by icebath. Move it away, then install "+
			"the service again.")
	}
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		return unit, lines, refused(ServiceCommandFailed, "The folder "+filepath.Dir(entry)+" could not be created: "+err.Error()+".")
	}
	if err := fsx.Write(entry, wide(startupScript(dir)), 0o600); err != nil {
		return unit, lines, refused(ServiceCommandFailed, "The Startup folder entry "+entry+" could not be written: "+err.Error()+".")
	}
	unit.Supervisor.Scope, unit.File, unit.Enabled = StartupScope, entry, approved(filepath.Base(entry))
	lines = append(lines, said(entry))
	if !unit.Enabled {
		lines = append(lines, "The entry is turned off in the startup apps settings of Windows, as it was. Turn it on there to start the "+
			"server at sign-in.")
	}
	return unit, lines, nil
}

// removeStartup deletes the Startup folder entry of the task name once the task is registered, which would otherwise start the server a
// second time at sign-in, and says what it did.
func removeStartup(name string) []string {
	entry, ok := startupEntry(name)
	if !ok {
		return nil
	}
	data, ok := readDefinition(entry)
	if !ok || !strings.HasPrefix(narrow(data), "' "+ownedMark) {
		return nil
	}
	if err := os.Remove(entry); err != nil && !errors.Is(err, os.ErrNotExist) {
		return []string{"The Startup folder entry " + entry + " could not be removed (" + err.Error() + "), so it still starts the icebath " +
			"server at sign-in beside the task. Delete it yourself."}
	}
	return []string{"Removed the Startup folder entry " + entry + ", which the scheduled task replaces."}
}

func (u Unit) remove(ctx context.Context) ([]string, error) {
	if u.Kind != Task {
		return nil, refused(ServiceForeign, capital(u.Said())+" was not written by icebath. Remove it with the tool that created it.")
	}
	var lines []string
	if u.Scope == StartupScope {
		if err := os.Remove(u.File); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, refused(ServiceCommandFailed, "The Startup folder entry "+u.File+" could not be removed: "+err.Error()+".")
		}
		lines = append(lines, "Removed the Startup folder entry "+u.File+".")
	} else {
		if _, err := manage(ctx, system32("schtasks.exe"), "/Delete", "/TN", u.Name, "/F"); err != nil {
			return nil, err
		}
		lines = append(lines, "Deleted the scheduled task "+u.Name+".")
		lines = append(lines, removeStartup(u.Name)...)
	}
	script := filepath.Join(u.Folder, launcherName)
	if err := os.Remove(script); err != nil && !errors.Is(err, os.ErrNotExist) {
		return lines, refused(ServiceCommandFailed, "The launcher "+script+" could not be removed: "+err.Error()+".")
	}
	return append(lines, "Removed "+script+"."), nil
}

// systemPolicy is the registry key that holds the User Account Control settings of this computer.
const systemPolicy = `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`

// builtinAdministrator is the relative identifier of the account Windows creates as the built-in Administrator.
const builtinAdministrator = 500

// taskElevates reports whether the task scheduler would start a sign-in task of this account with a full administrator token while the
// account's desktop runs without one, which it does for the built-in Administrator account with Admin Approval Mode on, whatever run
// level the task asks for. A server started with that token refuses every ordinary window of the account, so such an account gets the
// Startup folder entry instead, which the desktop shell runs with its own rights. User Account Control turned off, or Admin Approval
// Mode off, runs the desktop elevated too, so every window reaches the server and nothing changes.
func taskElevates() bool {
	owner, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sid := owner.User.Sid
	if count := sid.SubAuthorityCount(); count == 0 || sid.SubAuthority(uint32(count)-1) != builtinAdministrator {
		return false
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, systemPolicy, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	// Windows treats a missing EnableLUA as on and a missing FilterAdministratorToken as off.
	if lua, _, err := key.GetIntegerValue("EnableLUA"); err == nil && lua == 0 {
		return false
	}
	filter, _, err := key.GetIntegerValue("FilterAdministratorToken")
	return err == nil && filter == 1
}

// elevatedReason says why a sign-in task of this account is not used when taskElevates holds.
const elevatedReason = "Windows starts a scheduled task of the built-in Administrator account with full administrator rights while " +
	"Admin Approval Mode keeps its desktop without them, and the programs of this account cannot reach a server started that way"

// advice says what to do about a scheduled task that Windows starts with administrator rights the account's desktop programs lack,
// which a change of the User Account Control settings after the install brings about.
func advice(u Unit) []string {
	if u.Kind != Task || u.Scope == StartupScope || !taskElevates() {
		return nil
	}
	return []string{elevatedReason + ". Install the service again, which then starts the icebath server from the Startup folder when you " +
		"sign in."}
}

// awaken has nothing to bring up on Windows: the task scheduler always runs.
func awaken(context.Context) string {
	return ""
}

// fingerprint returns the short hash of a task definition that its description records, computed over the definition with the
// fingerprint left out.
func fingerprint(definition string) string {
	sum := sha256.Sum256([]byte(definition))
	return hex.EncodeToString(sum[:4])
}

// fingerprinted matches the fingerprint a task description records.
var fingerprinted = lazyRegexp(`Definition ([0-9a-f]{8})\.`)
