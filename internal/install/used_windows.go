package install

import (
	"context"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// taskProbeWait bounds each Task Scheduler query made while probing whether this user has used icebath.
const taskProbeWait = 5 * time.Second

// runsAsMe reports false on Windows, which does not use systemd units.
func runsAsMe(string) bool {
	return false
}

// platformServiceHomes discovers data folders from the current Windows user's registry environment, Startup-folder launchers, Scheduled
// Tasks, and Windows services running as this account.
func platformServiceHomes(homeDir string, protected []string) []string {
	var out []string
	if raw, ok := UserVar(home.Variable); ok {
		if raw = strings.TrimSpace(expanded(raw)); raw != "" {
			out = append(out, raw)
		}
	}
	out = append(out, startupLauncherHomes(homeDir, protected)...)
	out = append(out, scheduledTaskHomes(homeDir, protected)...)
	out = append(out, userServiceHomes()...)
	return out
}

// startupLauncherHomes inspects icebath Startup-folder scripts and the launchers they invoke.
func startupLauncherHomes(homeDir string, protected []string) []string {
	var folders []string
	if folder, err := windows.KnownFolderPath(windows.FOLDERID_Startup, 0); err == nil && folder != "" {
		folders = append(folders, folder)
	}
	if appdata := strings.TrimSpace(os.Getenv("APPDATA")); filepath.IsAbs(appdata) {
		fallback := filepath.Join(appdata, "Microsoft", "Windows", "Start Menu", "Programs", "Startup")
		if !slices.ContainsFunc(folders, func(existing string) bool { return samePath(existing, fallback) }) {
			folders = append(folders, fallback)
		}
	}
	var out []string
	for _, folder := range folders {
		entries, err := os.ReadDir(folder)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasPrefix(strings.ToLower(entry.Name()), "icebath") {
				continue
			}
			out = append(out, homesFromDefinitionFile(filepath.Join(folder, entry.Name()), homeDir, protected, false, true)...)
		}
	}
	return out
}

// scheduledTaskHomes inspects the current user's icebath Scheduled Tasks and reads the launcher scripts their actions start.
func scheduledTaskHomes(homeDir string, protected []string) []string {
	sid, account, err := own()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), taskProbeWait)
	rawList, err := proc.Helper(ctx, nil, system32("schtasks.exe"), "/Query", "/FO", "CSV", "/NH").Output()
	cancel()
	if err != nil {
		return nil
	}
	rows := csv.NewReader(strings.NewReader(narrow(rawList)))
	rows.FieldsPerRecord, rows.LazyQuotes = -1, true
	var names []string
	for {
		row, readErr := rows.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil || len(row) == 0 {
			continue
		}
		name := strings.TrimLeft(strings.TrimSpace(row[0]), `\`)
		base := name
		if idx := strings.LastIndexByte(base, '\\'); idx >= 0 {
			base = base[idx+1:]
		}
		if strings.HasPrefix(strings.ToLower(base), "icebath") && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	var out []string
	for _, name := range names {
		qctx, qcancel := context.WithTimeout(context.Background(), taskProbeWait)
		rawXML, err := proc.Helper(qctx, nil, system32("schtasks.exe"), "/Query", "/TN", name, "/XML").Output()
		qcancel()
		if err != nil {
			continue
		}
		var task registered
		decoder := xml.NewDecoder(strings.NewReader(narrow(rawXML)))
		decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
		if decoder.Decode(&task) != nil {
			continue
		}
		if !taskRunsAsUser(task, sid, account) {
			continue
		}
		for _, action := range task.Actions.Exec {
			command := strings.Trim(strings.TrimSpace(action.Command), `"`)
			combined := `"` + command + `" ` + action.Arguments
			homes, _, launchers := definitionHomes(combined, homeDir)
			out = append(out, homes...)
			for _, launcher := range launchers {
				out = append(out, homesFromDefinitionFile(launcher, homeDir, protected, false, false)...)
			}
		}
	}
	return out
}

// taskRunsAsUser reports whether a parsed scheduled task runs under the current Windows account (matched by SID, DOMAIN\user, or local
// username when the domain is omitted).
func taskRunsAsUser(task registered, sid, account string) bool {
	if len(task.Principals) == 0 {
		return false
	}
	who := strings.TrimSpace(task.Principals[0].UserID)
	if who == "" {
		return false
	}
	if strings.EqualFold(who, sid) || account != "" && strings.EqualFold(who, account) {
		return true
	}
	if _, short, ok := strings.Cut(account, `\`); ok && short != "" && !strings.Contains(who, `\`) {
		return strings.EqualFold(who, short)
	}
	return false
}

// userServiceHomes inspects Windows SCM services running icebath server under the current OS account.
func userServiceHomes() []string {
	m, err := manager()
	if err != nil {
		return nil
	}
	defer m.Disconnect()
	names, err := m.ListServices()
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range names {
		service, err := open(m, name, windows.SERVICE_QUERY_CONFIG)
		if err != nil {
			continue
		}
		config, err := service.Config()
		service.Close()
		if err != nil {
			continue
		}
		argv, err := windows.DecomposeCommandLine(config.BinaryPathName)
		if err != nil || !serves(argv) {
			continue
		}
		profile, other, ok := serviceAccount(config.ServiceStartName)
		if !ok || other != "" {
			continue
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
		if folder, ok := folderOf(func(variable string) string { return env[strings.ToUpper(variable)] }, profile); ok {
			out = append(out, folder)
		}
	}
	return out
}
