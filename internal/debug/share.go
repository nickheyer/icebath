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

	"github.com/nickheyer/icebath/v2/internal/config"
	debugconfig "github.com/nickheyer/icebath/v2/internal/debug/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a paste whose time is up and that would not delete is tried again before it is given up
const giveUp = 24 * time.Hour

// How long a change of the list of pastes waits for another process changing it
const pendingWait = 10 * time.Second

// A paste a debug report was shared as
type Link struct {
	// Part of the report it holds, its address, and the service it is on
	Title, Address, Service string
	// When it is deleted, or when the service drops it where it can't be deleted; zero for a paste kept for good
	Until time.Time
	// The paste is deleted when its time is up, rather than dropped by the service
	Deletes bool
}

// What sharing a report came to: the pastes made, and the parts that could not be uploaded with why
type Shared struct {
	Links    []Link
	Failures []string
}

// Uploads the report collected under the token exactly as it was collected, each part to the first paste service that takes it, and keeps
// the pastes of the services that delete them to be deleted once the time the settings keep them passed. The report itself must go; a log
// shared whole that no service took is told among the failures
func (d *Debug) Share(ctx context.Context, cfg *config.Config, token string) (Shared, error) {
	d.Sweep(ctx)
	bundle, ok := d.take(token)
	if !ok {
		return Shared{}, errors.New("That report is no longer kept, as a report is kept 15 minutes after it is made. Make it again, then share it.")
	}
	services := d.Ordered()
	if len(services) == 0 {
		return Shared{}, errors.New("No paste service is there to share the report through, so nothing left this computer.")
	}
	keep := d.config.GetDuration(debugconfig.Retention)
	var out Shared
	for i, part := range bundle.Parts {
		address, service, failures := d.upload(ctx, cfg, services, part.Text, keep)
		if address == "" {
			if i == 0 {
				return Shared{}, fmt.Errorf("No paste service took the report, so nothing left this computer. %s", strings.Join(failures, " "))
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
	var kept []pending
	for _, link := range out.Links {
		if link.Deletes {
			kept = append(kept, pending{Address: link.Address, Service: serviceOf(services, link), Title: link.Title, Due: link.Until})
		}
	}
	if len(kept) > 0 {
		if err := d.change(func(list []pending) []pending { return append(list, kept...) }); err != nil {
			out.Failures = append(out.Failures, "The pastes could not be kept to be deleted later, so delete them yourself when you are done: "+
				err.Error())
		}
	}
	return out, nil
}

// Name of the service of the link among the services
func serviceOf(services []Service, link Link) string {
	for _, service := range services {
		if service.Title == link.Service {
			return service.Name
		}
	}
	return link.Service
}

// Uploads the text to the first service that takes it, each within the time an upload may take: the address and the service, else why
// each service did not take it
func (d *Debug) upload(ctx context.Context, cfg *config.Config, services []Service, text string, keep time.Duration) (string, Service,
	[]string) {
	limit := d.config.GetDuration(debugconfig.Timeout)
	client := httpx.Client(cfg.Getenv, limit)
	var failures []string
	for _, service := range services {
		if service.Most > 0 && len(text) > service.Most {
			failures = append(failures, fmt.Sprintf("%s takes at most %s.", service.Title, strs.Size(float64(service.Most))))
			continue
		}
		upload, cancel := context.WithTimeout(ctx, limit)
		address, err := service.Upload(upload, client, text, keep)
		cancel()
		if err == nil {
			return strings.TrimSpace(address), service, nil
		}
		failures = append(failures, service.Title+": "+strs.Full(redact.Shared(err.Error())))
	}
	return "", Service{}, failures
}

// Deletes the pastes at the addresses, each on the service it is of, and forgets them among the pastes kept: what came of each, in the
// order given
func (d *Debug) Delete(ctx context.Context, cfg *config.Config, addresses []string) []Deleted {
	d.Sweep(ctx)
	limit := d.config.GetDuration(debugconfig.Timeout)
	client := httpx.Client(cfg.Getenv, limit)
	var out []Deleted
	var gone []string
	for _, address := range addresses {
		address = strings.TrimSpace(address)
		service, ok := d.owner(address)
		switch {
		case !ok:
			out = append(out, Deleted{Address: address, Said: "That is the address of no paste service icebath knows."})
			continue
		case service.Delete == nil:
			out = append(out, Deleted{Address: address, Said: d.Fate(service)})
			continue
		}
		deleting, cancel := context.WithTimeout(ctx, limit)
		err := service.Delete(deleting, client, address)
		cancel()
		if err != nil {
			out = append(out, Deleted{Address: address, Said: "It could not be deleted: " + strs.Full(redact.Shared(err.Error()))})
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

// What came of deleting one paste
type Deleted struct {
	Address string
	Done    bool
	Said    string
}

// Pastes shared that are kept to be deleted, the first due first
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

// Deletes the pastes whose time is up, each on the service it is of: one deleted, or past its time by a day and still there, is forgotten,
// one that failed is tried again by the next sweep. Never fails the work that asked for it
func (d *Debug) Sweep(ctx context.Context) {
	list, err := d.read()
	if err != nil || len(list) == 0 {
		return
	}
	limit := d.config.GetDuration(debugconfig.Timeout)
	client := httpx.Client(d.config.Getenv, limit)
	now := time.Now()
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

// A paste kept to be deleted, as the list of them keeps it
type pending struct {
	Address string    `json:"address"`
	Service string    `json:"service"`
	Title   string    `json:"title,omitempty"`
	Due     time.Time `json:"due"`
}

// File of the pastes kept to be deleted, in the icebath folder, which every process of it shares
func (d *Debug) pendingPath() string {
	return filepath.Join(d.config.Dir(), "pastes", "pending.json")
}

// The pastes kept to be deleted, none when the file is not there; an entry that does not read is left out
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
		return nil, fmt.Errorf("The list of pastes to delete, %s, does not read: %w", d.pendingPath(), err)
	}
	return slices.DeleteFunc(list, func(p pending) bool { return p.Address == "" }), nil
}

// Changes the list of pastes kept to be deleted under the lock beside it, so two processes never change it at once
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
