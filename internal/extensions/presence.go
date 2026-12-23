package extensions

import (
	"cmp"
	"context"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/apps"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// Presence limits: the timeout and size cap of one pinned manifest file read.
const (
	presenceWait = 5 * time.Second
	presenceSize = 256 << 10
)

// Presence states of a catalog extension's program on this computer: present, missing (not installed, too old, or on an operating
// system or GPU it does not support), installed but not running, or unknown.
const (
	PresencePresent    = apps.PresencePresent
	PresenceMissing    = apps.PresenceMissing
	PresenceNotRunning = apps.PresenceNotRunning
	PresenceUnknown    = apps.PresenceUnknown
)

// presenceRank orders presence states from worst to best, so the worst server of an extension speaks for it.
func presenceRank(state string) int {
	switch state {
	case PresenceNotRunning:
		return 1
	case PresencePresent:
		return 2
	case PresenceUnknown:
		return 3
	}
	return 0
}

// githubRepo matches a GitHub repository URL whose pinned files can be read raw.
var githubRepo = lazyRegexp(`^https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// pinnedFiles are the manifest files read at a catalog entry's pinned commit.
var pinnedFiles = []string{ManifestFile, portableFile, ".claude-plugin/" + portableFile, "mcp.json", ".mcp.json"}

// PresenceState is whether the program a catalog extension drives is on this computer, before it is installed.
type PresenceState struct {
	Name, Title, Description, Tier string
	Platforms                      []string
	// State is PresencePresent, PresenceMissing, PresenceNotRunning, or PresenceUnknown; Sentence says what is missing.
	State, Sentence string
	Disclosure      string
}

// pinKey identifies a catalog pin; a pin never changes, so its manifest is read once.
type pinKey struct{ repo, commit, subdir string }

// pins caches the manifests read at catalog pins, nil for a pin with no readable manifest.
type pins struct {
	mu   sync.Mutex
	read map[pinKey]*Manifest
}

// pinManifest returns the manifest of entry at its pinned commit, read from the repository's raw files. ok is false when the files cannot be
// read now, which is never remembered; a pin without a manifest is remembered as nil.
func (h *Extensions) pinManifest(ctx context.Context, cfg *config.Config, entry Entry) (*Manifest, bool) {
	key := pinKey{entry.Repo, entry.Commit, entry.Subdir}
	h.pins.mu.Lock()
	m, seen := h.pins.read[key]
	h.pins.mu.Unlock()
	if seen {
		return m, true
	}
	match := githubRepo().FindStringSubmatch(strings.TrimSpace(entry.Repo))
	if match == nil {
		return nil, false
	}
	client := web.Client(cfg, presenceWait, true)
	files := fstest.MapFS{}
	for _, name := range pinnedFiles {
		address := "https://raw.githubusercontent.com/" + match[1] + "/" + match[2] + "/" + entry.Commit + "/" + path.Join(entry.Subdir, name)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, false
		}
		resp, err := client.Do(request)
		if err != nil {
			return nil, false
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, presenceSize+1))
		resp.Body.Close()
		switch {
		case err != nil || resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound:
			return nil, false
		case resp.StatusCode == http.StatusOK && len(data) <= presenceSize:
			files[name] = &fstest.MapFile{Data: data, Mode: 0o644}
		}
	}
	m, err := readManifest(files, entry.Name)
	if err != nil {
		m = nil
	}
	h.pins.mu.Lock()
	if h.pins.read == nil {
		h.pins.read = map[pinKey]*Manifest{}
	}
	h.pins.read[key] = m
	h.pins.mu.Unlock()
	return m, true
}

// presenceOf judges whether the programs entry's MCP servers drive are on this computer. A server that declares the desktop application
// it drives is judged by that declaration: installed, new enough, on a supported system and GPU, and running. Otherwise a server started
// from a file inside the extension, and a remote server, need nothing installed, and a launch command that resolves on PATH is present.
// The worst server wins.
func (h *Extensions) presenceOf(ctx context.Context, cfg *config.Config, entry Entry) (string, string) {
	m, ok := h.pinManifest(ctx, cfg, entry)
	if !ok || m == nil || len(m.Servers) == 0 {
		return PresenceUnknown, ""
	}
	title := cmp.Or(entry.Title, m.Title, entry.Name)
	state, sentence := PresenceUnknown, ""
	worse := func(next, said string) {
		if presenceRank(next) < presenceRank(state) {
			state, sentence = next, said
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		server := m.Servers[name]
		if declared, err := server.Declaration(name); err == nil && declared.Declared() {
			worse(declared.Presence(title))
			continue
		}
		command := strings.TrimSpace(server.Command)
		if server.URL != "" || command == "" || strings.Contains(command, "$") || strings.ContainsAny(command, `/\`) {
			continue
		}
		if _, err := exec.LookPath(command); err != nil {
			worse(PresenceMissing, "needs "+command+", which is not installed on this computer")
			continue
		}
		worse(PresencePresent, "")
	}
	return state, sentence
}

// presences judges entries in parallel, so the answer waits one read timeout rather than one per entry.
func (h *Extensions) presences(ctx context.Context, cfg *config.Config, entries []Entry) []PresenceState {
	out := make([]PresenceState, len(entries))
	var wg sync.WaitGroup
	for i, entry := range entries {
		out[i] = PresenceState{Name: entry.Name, Title: entry.Title, Description: firstSentence(entry.Description), Tier: entry.Tier,
			Platforms: entry.Platforms, Disclosure: entry.Disclosure()}
		if out[i].Title == "" {
			out[i].Title = entry.Name
		}
		wg.Go(func() { out[i].State, out[i].Sentence = h.presenceOf(ctx, cfg, entry) })
	}
	wg.Wait()
	return out
}

// runsHere reports whether entry supports this operating system.
func runsHere(entry Entry) bool {
	return len(entry.Platforms) == 0 || slices.Contains(entry.Platforms, runtime.GOOS)
}

// Presence returns, for the named catalog extensions this computer can run and in the order asked, whether the program each drives is
// installed here. Unknown, removed, and other-system names are left out.
func (h *Extensions) Presence(ctx context.Context, cfg *config.Config, names []string) []PresenceState {
	entries, _, _ := h.Offered(ctx, cfg, false)
	var picked []Entry
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		if i := slices.IndexFunc(entries, func(entry Entry) bool { return entry.Name == name }); i >= 0 && runsHere(entries[i]) {
			picked = append(picked, entries[i])
		}
	}
	return h.presences(ctx, cfg, picked)
}

// Onboarding returns the catalog extensions picked for new users that this computer can run, each with its presence.
func (h *Extensions) Onboarding(ctx context.Context, cfg *config.Config) []PresenceState {
	entries, _, _ := h.Offered(ctx, cfg, false)
	var picked []Entry
	for _, entry := range entries {
		if entry.Onboarding && runsHere(entry) {
			picked = append(picked, entry)
		}
	}
	return h.presences(ctx, cfg, picked)
}
