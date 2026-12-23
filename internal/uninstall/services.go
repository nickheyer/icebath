package uninstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// serviceTitle names the service definition that runs the icebath server for the settings folder.
const serviceTitle = "Server service"

// services returns the service definition that runs the icebath server for the settings folder dir, with how an uninstall removes it. It
// goes with the program when it launches this installation's program, and with the data when every profile's data goes, since its
// server would otherwise start again on a removed program or recreate the removed folder. A definition icebath did not write, one this
// account may not change, and one the service manager refuses to use are kept, with the command that removes them.
func services(ctx context.Context, dir string) []Leftover {
	unit, has, err := install.UnitOf(ctx, dir)
	if !has {
		if err != nil {
			return []Leftover{{Title: serviceTitle, Where: dir, Part: Program | Data,
				Kept: "Kept because the service manager did not say whether a service runs the icebath server for this folder: " +
					strs.Full(err.Error())}}
		}
		return nil
	}
	l := Leftover{Title: serviceTitle, Where: cmpWhere(unit), Part: Data, Runs: true}
	if unit.Program == "" || install.IDOf(unit.Program) == install.ID() {
		l.Part |= Program
	}
	var refusal *install.Refusal
	switch {
	case errors.As(err, &refusal):
		l.Kept = strs.Full(refusal.Said) + " Remove it with: " + removal(unit)
		return []Leftover{l}
	case err != nil:
		l.Kept = "Kept because the service manager could not be asked about it: " + strs.Full(err.Error())
		return []Leftover{l}
	case !unit.Owned:
		l.Kept = "Kept because icebath did not write it. Remove it with: " + removal(unit)
		return []Leftover{l}
	case !changeable(unit):
		l.Kept = "Needs administrator rights. Remove it with: " + removal(unit)
		return []Leftover{l}
	}
	l.Remove = func(ctx context.Context) error {
		_, err := unit.Remove(ctx)
		return err
	}
	// Removing the service that runs this server stops this server, so it goes last, once the summary was sent.
	if self := install.Supervised(); self.Kind == unit.Kind && self.Name == unit.Name && self.Scope == unit.Scope {
		l.Runs, l.Ends = false, true
	}
	return []Leftover{l}
}

// cmpWhere names a service definition by its file, or by its name where the service manager keeps the definition itself.
func cmpWhere(unit install.Unit) string {
	if unit.File != "" {
		return unit.Name + " " + unit.File
	}
	return unit.Name
}

// changeable reports whether this account may turn off and delete the service definition: a system-wide systemd unit or launchd
// daemon needs root, and a runit or s6 service needs a folder this account can write.
func changeable(unit install.Unit) bool {
	switch unit.Kind {
	case install.Systemd, install.Launchd:
		return unit.Scope != "system" || os.Geteuid() == 0
	case install.Runit, install.S6:
		return writable(unit.Scope)
	}
	return true
}

// removal returns the command that turns off and deletes the service definition, for a person to run where icebath cannot.
func removal(unit install.Unit) string {
	switch unit.Kind {
	case install.Systemd:
		ctl, sudo := "systemctl --user", ""
		if unit.Scope != "user" {
			ctl, sudo = "sudo systemctl", "sudo "
		}
		return ctl + " disable --now " + unit.Name + " && " + sudo + "rm " + unit.File + " && " + ctl + " daemon-reload"
	case install.Launchd:
		sudo := ""
		if unit.Scope == "system" {
			sudo = "sudo "
		}
		return sudo + "launchctl bootout " + unit.Scope + "/" + unit.Name + " && " + sudo + "rm " + unit.File
	case install.Runit, install.S6:
		service, sudo := filepath.Join(unit.Scope, unit.Name), ""
		if !writable(unit.Scope) {
			sudo = "sudo "
		}
		down := sudo + "sv down " + service
		if unit.Kind == install.S6 {
			down = sudo + install.S6Program("s6-svc") + " -d " + service
		}
		return down + " && " + sudo + "rm -r " + service
	case install.Service:
		return "sc.exe stop " + unit.Name + " followed by sc.exe delete " + unit.Name + " in an administrator PowerShell"
	case install.Task:
		if unit.Scope == install.StartupScope {
			return "del \"" + unit.File + "\" followed by del \"" + filepath.Join(unit.Folder, "service", "server.vbs") + "\""
		}
		return "schtasks /Delete /TN \"" + unit.Name + "\" /F followed by del \"" + unit.File + "\""
	}
	return "the tool that installed it"
}

// writable reports whether this account can add and remove entries in folder.
func writable(folder string) bool {
	probe, err := os.CreateTemp(folder, ".icebath-uninstall-")
	if err != nil {
		return false
	}
	probe.Close()
	os.Remove(probe.Name())
	return true
}
