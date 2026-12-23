package debug

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	debugconfig "github.com/lotekrelay/icebath/v2/internal/debug/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// giveUp is how long after due time a failing paste deletion is retried before dropping it.
const giveUp = 24 * time.Hour

// pendingWait is the lock timeout when updating the pending-pastes file.
const pendingWait = 10 * time.Second

// Link describes an uploaded debug report paste.
type Link struct {
	// Part title, paste URL, and service display name.
	Title, Address, Service string
	// Scheduled deletion or service expiry time, or zero if permanent.
	Until time.Time
	// True when icebath actively deletes the paste rather than relying on service expiry.
	Deletes bool
}

// Shared reports uploaded paste links and any per-attachment upload errors.
type Shared struct {
	Links    []Link
	Failures []string
	// Full is set when the full masked report was shared, and clear for the allowlisted public summary.
	Full bool
}

// Share uploads the previously collected bundle identified by token and tracks deletable pastes. A token is uploaded once: a Share
// of it while another runs returns ErrSharing, one after it was shared returns ErrExpired, and one that every paste service
// rejected leaves the report to be shared again.
func (d *Debug) Share(ctx context.Context, cfg *config.Config, token string) (Shared, error) {
	d.Sweep(ctx)
	// The bundle is claimed for this upload, so a second Share of the token meanwhile uploads nothing, and given back when the
	// upload fails, so the share can be tried again.
	bundle, err := d.claim(token)
	if err != nil {
		return Shared{}, err
	}
	uploaded := false
	defer func() {
		if !uploaded {
			d.release(token)
		}
	}()
	services := d.Ordered()
	if len(services) == 0 {
		return Shared{}, errors.New("No paste service is configured, so nothing was uploaded.")
	}
	secrets := known(cfg)
	keep := d.config.GetDuration(debugconfig.Retention)
	out := Shared{Full: bundle.Full}
	for i, part := range bundle.Parts {
		address, service, failures := d.upload(ctx, cfg, services, secrets, part.Text, keep)
		if address == "" {
			if i == 0 {
				return Shared{}, fmt.Errorf("All paste services rejected the report, so nothing was uploaded. %s", strings.Join(failures, " "))
			}
			out.Failures = append(out.Failures, part.Title+": "+strings.Join(failures, " "))
			continue
		}
		link := Link{Title: part.Title, Address: address, Service: service.Title, Deletes: service.Delete != nil}
		switch {
		case service.Delete != nil:
			link.Until = time.Now().Add(keep)
		case service.Expiry != nil:
			link.Until = time.Now().Add(service.Expiry(keep))
		}
		out.Links = append(out.Links, link)
	}
	uploaded = true
	d.drop(token)
	var kept []pending
	for _, link := range out.Links {
		if link.Deletes {
			kept = append(kept, pending{Address: link.Address, Service: serviceOf(services, link), Title: link.Title, Due: link.Until})
		}
	}
	if len(kept) > 0 {
		// A paste already scheduled keeps one entry with the later deadline.
		err := d.change(func(list []pending) []pending {
			for _, entry := range kept {
				if i := slices.IndexFunc(list, func(p pending) bool { return p.Address == entry.Address }); i >= 0 {
					if entry.Due.After(list[i].Due) {
						list[i].Due = entry.Due
					}
					continue
				}
				list = append(list, entry)
			}
			return list
		})
		if err != nil {
			out.Failures = append(out.Failures, "Failed to schedule pastes for automatic deletion. Delete them manually when done: "+
				redact.Shared(err.Error(), secrets...))
		}
	}
	return out, nil
}

// serviceOf returns the internal Service.Name matching link.Service.
func serviceOf(services []Service, link Link) string {
	for _, service := range services {
		if service.Title == link.Service {
			return service.Name
		}
	}
	return link.Service
}

// upload tries each paste service in order until one accepts text, or returns per-service error messages.
func (d *Debug) upload(ctx context.Context, cfg *config.Config, services []Service, secrets []string, text string, keep time.Duration) (string,
	Service, []string) {
	limit := d.config.GetDuration(debugconfig.Timeout)
	client := httpx.Client(cfg.Getenv, limit)
	var failures []string
	for _, service := range services {
		if service.Most > 0 && len(text) > service.Most {
			failures = append(failures, fmt.Sprintf("%s accepts at most %s.", service.Title, strs.Size(float64(service.Most))))
			continue
		}
		upload, cancel := context.WithTimeout(ctx, limit)
		address, err := service.Upload(upload, client, text, keep)
		cancel()
		if err == nil {
			return strings.TrimSpace(address), service, nil
		}
		failures = append(failures, service.Title+": "+strs.Full(redact.Shared(err.Error(), secrets...)))
	}
	return "", Service{}, failures
}

// Delete removes each paste URL from its owning service and clears it from the pending deletion list.
func (d *Debug) Delete(ctx context.Context, cfg *config.Config, addresses []string) []Deleted {
	d.Sweep(ctx)
	secrets := known(cfg)
	limit := d.config.GetDuration(debugconfig.Timeout)
	client := httpx.Client(cfg.Getenv, limit)
	var out []Deleted
	var gone []string
	for _, address := range addresses {
		address = strings.TrimSpace(address)
		service, ok := d.owner(address)
		switch {
		case !ok:
			out = append(out, Deleted{Address: address, Said: "That URL does not belong to a known paste service."})
			continue
		case service.Delete == nil:
			out = append(out, Deleted{Address: address, Said: d.Fate(service)})
			continue
		}
		deleting, cancel := context.WithTimeout(ctx, limit)
		err := service.Delete(deleting, client, address)
		cancel()
		if err != nil {
			out = append(out, Deleted{Address: address, Said: "Delete failed: " + strs.Full(redact.Shared(err.Error(), secrets...))})
			continue
		}
		gone = append(gone, address)
		out = append(out, Deleted{Address: address, Done: true, Said: "Deleted."})
	}
	if len(gone) > 0 {
		d.change(func(list []pending) []pending {
			return slices.DeleteFunc(list, func(p pending) bool { return slices.Contains(gone, p.Address) })
		})
	}
	return out
}

// Deleted records the outcome of deleting a single paste URL.
type Deleted struct {
	Address string
	Done    bool
	Said    string
}

// Pending returns shared pastes scheduled for deletion, sorted soonest-due first.
func (d *Debug) Pending() []Link {
	list, _ := d.read()
	slices.SortFunc(list, func(a, b pending) int { return a.Due.Compare(b.Due) })
	var out []Link
	for _, p := range list {
		title := p.Service
		if service, ok := d.owner(p.Address); ok {
			title = service.Title
		}
		out = append(out, Link{Title: p.Title, Address: p.Address, Service: title, Until: p.Due, Deletes: true})
	}
	return out
}

// Sweep deletes pending pastes past their retention deadline, ignoring errors.
func (d *Debug) Sweep(ctx context.Context) {
	list, err := d.read()
	if err != nil || len(list) == 0 {
		return
	}
	now := time.Now()
	if !slices.ContainsFunc(list, func(p pending) bool { return !p.Due.After(now) }) {
		return
	}
	limit := d.config.GetDuration(debugconfig.Timeout)
	client := httpx.Client(d.config.Getenv, limit)
	var done []string
	for _, p := range list {
		if p.Due.After(now) {
			continue
		}
		service, ok := d.owner(p.Address)
		if !ok || service.Delete == nil {
			done = append(done, p.Address)
			continue
		}
		deleting, cancel := context.WithTimeout(ctx, limit)
		err := service.Delete(deleting, client, p.Address)
		cancel()
		if err == nil || now.Sub(p.Due) > giveUp {
			done = append(done, p.Address)
		}
	}
	if len(done) > 0 {
		d.change(func(list []pending) []pending {
			return slices.DeleteFunc(list, func(p pending) bool { return slices.Contains(done, p.Address) && !p.Due.After(now) })
		})
	}
}

// pending is a persisted paste entry scheduled for deletion.
type pending struct {
	Address string    `json:"address"`
	Service string    `json:"service"`
	Title   string    `json:"title,omitempty"`
	Due     time.Time `json:"due"`
}

// pendingPath returns the shared pending-pastes JSON file path.
func (d *Debug) pendingPath() string {
	return filepath.Join(d.config.Dir(), "pastes", "pending.json")
}

// read loads pending paste entries from disk, omitting entries with empty addresses.
func (d *Debug) read() ([]pending, error) {
	data, err := os.ReadFile(d.pendingPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []pending
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("Pending paste list %s is unreadable: %w", d.pendingPath(), err)
	}
	return slices.DeleteFunc(list, func(p pending) bool { return p.Address == "" }), nil
}

// change atomically updates pending.json under a file lock.
func (d *Debug) change(edit func(list []pending) []pending) error {
	path := d.pendingPath()
	release, err := fsx.Lock(context.Background(), path+".lock", pendingWait)
	if err != nil {
		return err
	}
	defer release()
	list, err := d.read()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(edit(list), "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}
