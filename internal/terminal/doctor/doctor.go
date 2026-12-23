package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	terminal *terminal.Terminal
}

// Register adds health checks for the configured command execution backend.
func Register(host *doctor.Doctor, tm *terminal.Terminal) {
	host.Register(checks{terminal: tm})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{{Name: "terminal.place", Title: "Where commands run", Area: doctor.AreaTools, Order: 20, Limit: 45 * time.Second,
		Run: c.place}, {Name: "terminal.scratch", Title: "Scratch folder", Area: doctor.AreaStorage, Order: 40, Limit: time.Minute,
		Run: scratch}}
	if backend, err := c.terminal.Configured(cfg); err == nil && backend.Remote {
		out = append(out, doctor.Check{Name: "terminal.machine", Title: "Machine commands run on", Area: doctor.AreaTools, Order: 21,
			Reach: doctor.Online, Limit: time.Minute, Run: c.machine})
	}
	return out
}

// place checks whether the configured command backend is valid and ready, offering a reset to local if unknown.
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.terminal.Configured(cfg)
	if err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "No valid command environment configured", Detail: doctor.Said(err),
			Fix: "Choose a command environment in /sandbox.", Key: "unknown"}
		if variable := c.terminal.Holder(cfg); variable != "" {
			finding.Fix = "Set " + variable + " to a valid command environment, or unset it."
		} else {
			finding.Repair = func(ctx context.Context) (string, error) {
				if err := switching(ctx); err != nil {
					return "", err
				}
				return "Commands now run locally.", cfg.Set(terminalconfig.Backend, "local")
			}
		}
		return []doctor.Finding{finding}, nil
	}
	place := c.terminal.Place(cfg, backend, "", false)
	var out []doctor.Finding
	for _, check := range place.Checks {
		if check.OK {
			continue
		}
		fix := check.Fix
		if fix == "" && check.Setting != "" {
			fix = "Change " + check.Setting + " in /sandbox."
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: backend.Title + ": " + check.Label + " " + strs.Lower(check.State),
			Detail: check.Detail, Fix: strs.Full(fix), Key: "check:" + check.Label})
	}
	if place.State != terminal.Ready && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: backend.Title + " cannot run agent commands", Detail: place.Why,
			Fix: "Set it up in /sandbox, or choose another environment there.", Key: "unready"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Commands run in " + strs.Filled(backend.Where, backend.Title)})
	}
	return out, nil
}

// switching refuses making commands run on this computer through /doctor fix and DoctorService.Run to whoever /sandbox and
// BackendService.Use refuse a switch of where commands run: a chat sender (tools.AuthorOf), a sender who may not lower a protection
// (tools.GuardOf), and a client the server holds to CanLower that nothing proves is the user, who waits for /confirm (server.Demand).
func switching(ctx context.Context) error {
	switch {
	case tools.AuthorOf(ctx) != (tools.Author{}):
		return errors.New("Only one of icebath's own clients can switch where commands run, not a chat app.")
	case tools.GuardOf(ctx) != "":
		return errors.New("Cannot switch command environments here. " + strs.Full(tools.GuardOf(ctx)))
	}
	return server.Demand(ctx, server.CanLower, "Making commands run on this computer")
}

// machine checks whether a remote backend responds to a probe command.
func (c checks) machine(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.terminal.Configured(cfg)
	if err != nil || c.terminal.Check(cfg) != nil {
		return nil, nil
	}
	if machine := strings.TrimSpace(c.terminal.Probe(ctx, cfg, backend)); machine != "" {
		return []doctor.Finding{{Status: doctor.Good, Text: backend.Title + " is reachable", Detail: machine}}, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: backend.Title + " is not responding to commands", Key: "silent",
		Fix: "Check " + backend.Title + " address and credentials in /sandbox, and verify the machine is running."}}, nil
}

// cacheHog is the size at which a cache folder no prune covers gets a warning.
const cacheHog = 1 << 30

// pruned lists the cache folders a prune already reaps.
var pruned = []string{"scratch", "terminal"}

// scratch reports the scratch folder tools get as TMPDIR, its size and idle prune age, entries the prune cannot remove as this user,
// and cache folders outside every prune that reached cacheHog, since nothing ever reclaims those. A TMPDIR the user or the system set to
// another folder is shown, not judged.
func scratch(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := cfg.ProfileDir(cfg.Profile())
	folder := terminal.Scratch(dir)
	if folder == "" {
		folder = filepath.Join(dir, "cache", "scratch")
		return []doctor.Finding{{Status: doctor.Warn, Text: "The scratch folder cannot be created", Detail: folder, Key: "missing",
			Fix: "Make " + filepath.Dir(folder) + " writable by the user icebath runs as."}}, nil
	}
	out := []doctor.Finding{{Status: doctor.Good, Text: "Tools use the scratch folder as TMPDIR", Key: "scratch",
		Detail: strs.Bytes(terminal.Usage(ctx, folder)) + ", entries removed after " + strs.Span(terminal.ScratchIdle) + " idle"}}
	for _, stuck := range terminal.Stuck(ctx, folder) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The prune cannot remove " + stuck.Name, Detail: stuck.Why,
			Key: "stuck:" + stuck.Name, Fix: "Remove " + filepath.Join(folder, stuck.Name) + " as the user that owns its files."})
	}
	cache := filepath.Join(dir, "cache")
	entries, _ := os.ReadDir(cache)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 || slices.Contains(pruned, entry.Name()) {
			continue
		}
		if used := terminal.Usage(ctx, filepath.Join(cache, entry.Name())); used >= cacheHog {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "cache/" + entry.Name() + " takes " + strs.Bytes(used) +
				" and nothing prunes it", Key: "hog:" + entry.Name(),
				Fix: "Move task files under cache/scratch so they are pruned, or delete the folder when it is no longer needed."})
		}
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" && filepath.Clean(tmp) != folder {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "TMPDIR is set to " + tmp + ", so icebath leaves it alone", Key: "tmpdir"})
	}
	return out, ctx.Err()
}
