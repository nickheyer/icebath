package extensions

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/places"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// trustFile stores per-project extension approval decisions and settings inside the profile directory.
const trustFile = "project-extensions.json"

// Cache lifetimes for directory discovery and folder content digests.
const (
	findFor   = 2 * time.Second
	digestFor = 2 * time.Second
)

// Project-local extension states for sessions working in a project directory.
const (
	// Approved for the current file digest and enabled.
	PlaceOn = "on"
	// Denied or disabled by the user.
	PlaceOff = "off"
	// Newly discovered; awaiting user approval.
	PlaceWaiting = "waiting"
	// Files changed since approval; awaiting re-approval.
	PlaceChanged = "changed"
	// Invalid manifest or incompatible runtime/version.
	PlaceBroken = "broken"
)

// Agreement records the user's approval decision and isolated settings for a project-local extension directory.
type Agreement struct {
	Dir      string         `json:"dir"`
	Identity string         `json:"identity"`
	Root     string         `json:"root"`
	Name     string         `json:"name"`
	Digest   string         `json:"digest"`
	On       bool           `json:"on"`
	At       time.Time      `json:"at"`
	Reach    Reach          `json:"reach"`
	Settings map[string]any `json:"settings,omitempty"`
}

// Local represents a discovered project-local extension and its approval state.
type Local struct {
	// Extension metadata with Place set to the project root.
	Extension *Extension
	Found     places.Found
	// Filesystem identity and current directory digest.
	Identity, Digest string
	State            string
	// User-facing reason for broken or waiting states.
	Why string
	// Replaces is true when an extension with the same name is installed in the profile.
	Replaces bool
	// Most recent user decision for this directory, or nil if undecided.
	Agreed *Agreement
}

// placing holds project-local extension guests, activity timestamps, discovery caches, and pending prompts.
type placing struct {
	mu sync.Mutex
	// Running project-local guests keyed by profile and extension directory.
	guests map[placeKey]*Guest
	// Last session activity timestamp keyed by profile and project root.
	worked map[placeKey]time.Time
	// Unattended deferral reasons keyed by profile and extension directory.
	unasked map[placeKey]string
	// In-flight approval prompts keyed by profile|dir|digest so concurrent lookups wait together.
	asking map[string]chan struct{}
	// Cached directory scan results keyed by profile and working folder.
	finds map[placeKey]placeFind
	// Cached extension directory content digests keyed by directory.
	digests map[string]placeDigest
	// Recently skipped extension directories and reasons, keyed by profile and directory.
	refused map[placeKey]string
	// Cached active project extensions keyed by profile.
	allowed map[string]placedOn
}

// placedOn caches active project extensions for a profile along with the read timestamp.
type placedOn struct {
	at         time.Time
	extensions []*Extension
}

type placeKey struct{ profile, dir string }

// placeFind caches directory discovery results and skipped folders.
type placeFind struct {
	at      time.Time
	found   []places.Found
	refused []places.Refused
}

// placeDigest caches a directory tree digest along with its file stamp.
type placeDigest struct {
	stamp, digest string
	at            time.Time
}

// ProjectsOn reports whether project-local extension loading is enabled for cfg.
func ProjectsOn(cfg *config.Config) bool {
	return cfg != nil && cfg.GetBool(extensionsconfig.Projects)
}

// placeID returns a short stable hash identifier for a project extension directory.
func placeID(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:6])
}

// Locals discovers project-local extensions for folder, evaluates their approval state, and returns skipped directories.
func (h *Extensions) Locals(cfg *config.Config, folder string) ([]*Local, []places.Refused) {
	if !ProjectsOn(cfg) || folder == "" || !filepath.IsAbs(folder) {
		return nil, nil
	}
	root := places.Root(folder)
	found, refused := h.find(cfg.Profile(), folder, root)
	agreements := h.Agreements(cfg)
	var out []*Local
	for _, f := range found {
		out = append(out, h.placeOf(cfg, f, root, agreements))
	}
	return out, refused
}

// find scans folder for project extensions using a short-lived cache and records skipped directories for diagnostics.
func (h *Extensions) find(profile, folder, root string) ([]places.Found, []places.Refused) {
	key := placeKey{profile, folder}
	h.projects.mu.Lock()
	kept, ok := h.projects.finds[key]
	h.projects.mu.Unlock()
	if ok && time.Since(kept.at) < findFor {
		return kept.found, kept.refused
	}
	found, refused := places.Find(folder, root)
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if h.projects.finds == nil {
		h.projects.finds, h.projects.refused = map[placeKey]placeFind{}, map[placeKey]string{}
	}
	if len(h.projects.finds) > filesKept {
		clear(h.projects.finds)
	}
	h.projects.finds[key] = placeFind{at: time.Now(), found: found, refused: refused}
	for _, r := range refused {
		h.projects.refused[placeKey{profile, r.Dir}] = r.Why
	}
	return found, refused
}

// placeOf reads a discovered project extension and evaluates its state against saved agreements.
func (h *Extensions) placeOf(cfg *config.Config, f places.Found, root string, agreements []Agreement) *Local {
	id := placeID(f.Dir)
	e := &Extension{Name: f.Name, Dir: f.Dir, Place: root,
		data: filepath.Join(cfg.ProfileDir(cfg.Profile()), "extension-data", "projects", id, f.Name),
		log:  filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "extensions", "projects", id+"-"+f.Name+".log")}
	l := &Local{Extension: e, Found: f, Replaces: h.Has(cfg, f.Name)}
	got := h.folders.get(f.Dir)
	e.Manifest = got.manifest
	l.Identity, _ = places.Identity(f.Dir)
	l.Digest = h.digestOf(f.Dir)
	e.Record = Record{Source: FromFolder, URL: f.Dir, Digest: l.Digest}
	for i := range agreements {
		if agreements[i].Identity == l.Identity && agreements[i].Dir == f.Dir {
			l.Agreed = &agreements[i]
		}
	}
	switch {
	case got.err != nil:
		l.State, l.Why = PlaceBroken, strs.Full(got.err.Error())
	case e.Manifest.Name != f.Name:
		l.State, l.Why = PlaceBroken, "Folder name is "+f.Name+", but manifest declares "+e.Manifest.Name+"."
	case e.Manifest.Code() && !slices.Contains(h.Forms(), e.Manifest.Runtime):
		l.State, l.Why = PlaceBroken, "Uses runtime "+e.Manifest.Runtime+", which this icebath build does not support."
	case Older(e.Manifest.Icebath):
		l.State, l.Why = PlaceBroken, "Requires icebath "+e.Manifest.Icebath+" or newer."
	case l.Agreed == nil:
		l.State, l.Why = PlaceWaiting, h.unaskedWhy(cfg.Profile(), f.Dir, "Waiting for approval from a session working in this project.")
	case l.Agreed.Digest != l.Digest:
		l.State, l.Why = PlaceChanged, h.unaskedWhy(cfg.Profile(), f.Dir, "Files changed since approval; waiting for re-approval.")
	case !l.Agreed.On:
		l.State, l.Why = PlaceOff, "Disabled by user."
	default:
		l.State, e.On = PlaceOn, true
	}
	if e.Problem == "" && l.State == PlaceBroken {
		e.Problem = l.Why
	}
	return l
}

// unaskedWhy returns the recorded deferral reason for dir, or otherwise if none exists.
func (h *Extensions) unaskedWhy(profile, dir, otherwise string) string {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if why := h.projects.unasked[placeKey{profile, dir}]; why != "" {
		return why
	}
	return otherwise
}

// digestOf computes or returns a cached content digest for dir, recomputing when directory files change.
func (h *Extensions) digestOf(dir string) string {
	h.projects.mu.Lock()
	kept, ok := h.projects.digests[dir]
	h.projects.mu.Unlock()
	if ok && time.Since(kept.at) < digestFor {
		return kept.digest
	}
	stamp, settled := treeStamp(dir)
	if ok && settled && kept.stamp == stamp {
		h.projects.mu.Lock()
		kept.at = time.Now()
		h.projects.digests[dir] = kept
		h.projects.mu.Unlock()
		return kept.digest
	}
	made, err := digest(dir)
	if err != nil {
		return ""
	}
	// Do not cache digests computed while files are still settling (mtime within granularity window) to avoid caching stale metadata.
	if !settled {
		return made
	}
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if h.projects.digests == nil || len(h.projects.digests) > filesKept {
		h.projects.digests = map[string]placeDigest{}
	}
	h.projects.digests[dir] = placeDigest{stamp: stamp, digest: made, at: time.Now()}
	return made
}

// treeStamp builds a path-and-version fingerprint for dir (excluding .git) and reports whether all files are settled.
func treeStamp(dir string) (string, bool) {
	var b strings.Builder
	all := true
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		version, settled := fsx.Settled(path)
		all = all && settled
		b.WriteString(path + " " + version + "\n")
		return nil
	})
	return b.String(), all
}

// Agreements returns saved project extension approval records for cfg's profile.
func (h *Extensions) Agreements(cfg *config.Config) []Agreement {
	var out []Agreement
	if data, err := os.ReadFile(filepath.Join(cfg.ProfileDir(cfg.Profile()), trustFile)); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// agreeing updates project-extensions.json under a file lock.
func (h *Extensions) agreeing(cfg *config.Config, change func(agreements []Agreement) []Agreement) error {
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), trustFile)
	release, err := fsx.Lock(h.ctx, path+".lock", 10*time.Second)
	if err != nil {
		return err
	}
	defer release()
	agreements := change(h.Agreements(cfg))
	data, err := json.MarshalIndent(agreements, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(path, append(data, '\n'), 0o600)
}

// agree saves the user's approval and enabled state for l while preserving existing extension settings.
func (h *Extensions) agree(cfg *config.Config, l *Local, on bool) error {
	err := h.agreeing(cfg, func(agreements []Agreement) []Agreement {
		var settings map[string]any
		agreements = slices.DeleteFunc(agreements, func(a Agreement) bool {
			if a.Identity == l.Identity && a.Dir == l.Found.Dir {
				settings = a.Settings
				return true
			}
			return false
		})
		agreed := Agreement{Dir: l.Found.Dir, Identity: l.Identity, Root: l.Extension.Place, Name: l.Extension.Name, Digest: l.Digest, On: on,
			At: time.Now().UTC(), Settings: settings}
		if m := l.Extension.Manifest; m != nil {
			agreed.Reach = m.Reach()
		}
		return append(agreements, agreed)
	})
	h.projects.mu.Lock()
	delete(h.projects.unasked, placeKey{cfg.Profile(), l.Found.Dir})
	h.projects.mu.Unlock()
	h.unsettle(cfg.Profile())
	if !on {
		h.stopPlace(cfg.Profile(), l.Found.Dir)
	}
	h.changed(cfg.Profile())
	return err
}

// TurnPlace enables or disables an already-approved project extension at dir.
func (h *Extensions) TurnPlace(cfg *config.Config, dir string, on bool) error {
	found := false
	err := h.agreeing(cfg, func(agreements []Agreement) []Agreement {
		for i := range agreements {
			if agreements[i].Dir == dir {
				agreements[i].On, found = on, true
			}
		}
		return agreements
	})
	if err == nil && !found {
		return errors.New("No approval decision exists yet for " + dir + ". Approve it first.")
	}
	h.unsettle(cfg.Profile())
	if !on {
		h.stopPlace(cfg.Profile(), dir)
	}
	h.changed(cfg.Profile())
	return err
}

// ForgetPlace removes the saved approval and settings for dir and stops its running process.
func (h *Extensions) ForgetPlace(cfg *config.Config, dir string) error {
	err := h.agreeing(cfg, func(agreements []Agreement) []Agreement {
		return slices.DeleteFunc(agreements, func(a Agreement) bool { return a.Dir == dir })
	})
	h.unsettle(cfg.Profile())
	h.stopPlace(cfg.Profile(), dir)
	h.changed(cfg.Profile())
	return err
}

// AllowPlace approves or disables the project extension at dir within folder for its current files.
func (h *Extensions) AllowPlace(cfg *config.Config, folder, dir string, on bool) error {
	locals, _ := h.Locals(cfg, folder)
	at := slices.IndexFunc(locals, func(l *Local) bool { return l.Found.Dir == dir })
	switch {
	case !ProjectsOn(cfg):
		return errors.New("Project extensions are disabled for this profile. Enable Project extensions with /settings extensions.projects first.")
	case at < 0:
		return errors.New("No project extension found at " + dir + " for " + folder + ".")
	case locals[at].State == PlaceBroken:
		return errors.New(locals[at].Why)
	}
	return h.agree(cfg, locals[at], on)
}

// PlaceReview formats the permission summary, replacement notice, scope restrictions, and scan findings for a project extension.
func (h *Extensions) PlaceReview(ctx context.Context, cfg *config.Config, l *Local) []string {
	m := l.Extension.Manifest
	if m == nil {
		return []string{l.Why}
	}
	lines := []string{strings.TrimSpace(cmp.Or(m.Title, m.Name)+" "+m.Version) + ", a project extension for " + l.Extension.Place +
		" in " + l.Found.Dir + "."}
	switch m.Runtime {
	case Program:
		lines = append(lines, "Runs as a native program on this computer with your permissions.")
	case Wasm:
		lines = append(lines, "Runs sandboxed inside icebath, restricted to the permissions listed here.")
	}
	lines = append(lines, h.Allows(m)...)
	if l.Replaces {
		lines = append(lines, "Overrides your profile-installed "+m.Name+" extension in this project's sessions.")
	}
	lines = append(lines, "Only this project's sessions receive its tools, hooks, commands, and prompt sections. All other capabilities "+
		"and trusted requests are disabled.")
	for _, name := range h.hiddenCommands(cfg, l) {
		lines = append(lines, "Command /"+name+" conflicts with a built-in command and will be skipped.")
	}
	if verdict, scanned, err := h.skills.Scan(ctx, cfg, l.Found.Dir, "community"); err == nil && scanned && verdict.Level != "safe" {
		lines = append(lines, "Security scan warning: "+strs.Line(verdict.Report))
	}
	return lines
}

// hiddenCommands returns project extension slash command names that collide with built-in commands (excluding any already overridden by the profile extension).
func (h *Extensions) hiddenCommands(cfg *config.Config, l *Local) []string {
	if h.commands == nil || l.Extension.Manifest == nil {
		return nil
	}
	var names []string
	for _, command := range l.Extension.Manifest.Commands {
		names = append(names, command.Name)
	}
	h.projects.mu.Lock()
	guest := h.projects.guests[placeKey{cfg.Profile(), l.Found.Dir}]
	h.projects.mu.Unlock()
	if guest != nil {
		for _, item := range Specs[protocolv1.Command](guest) {
			names = append(names, cmp.Or(item.Spec.GetName(), item.Key))
		}
	}
	own := map[string]bool{}
	if installed, ok := h.Extension(cfg, l.Extension.Name); ok && installed.Manifest != nil {
		for _, command := range installed.Manifest.Commands {
			own[command.Name] = true
		}
		if guest, ok := h.Runs(cfg.Profile(), l.Extension.Name); ok {
			for _, item := range Specs[protocolv1.Command](guest) {
				own[cmp.Or(item.Spec.GetName(), item.Key)] = true
			}
		}
	}
	taken := map[string]bool{}
	for _, command := range h.commands(cfg) {
		if len(command.Folders) > 0 {
			continue
		}
		for _, name := range append([]string{command.Name}, command.Aliases...) {
			taken[name] = true
		}
	}
	var out []string
	for _, name := range strs.Unique(names) {
		if taken[name] && !own[name] {
			out = append(out, name)
		}
	}
	return out
}

// Enter prompts for any unapproved or modified project extensions in env.Cwd and starts all approved code extensions.
func (h *Extensions) Enter(env *tools.Env) {
	if env == nil || env.Config == nil || env.Cwd == "" || Safe(env.Config) {
		return
	}
	cfg := env.Config
	locals, _ := h.Locals(cfg, env.Cwd)
	if len(locals) == 0 {
		return
	}
	h.work(cfg.Profile(), locals[0].Extension.Place)
	asked := false
	for _, l := range locals {
		if l.State == PlaceWaiting || l.State == PlaceChanged {
			h.ask(env, l)
			asked = true
		}
	}
	if asked {
		locals, _ = h.Locals(cfg, env.Cwd)
	}
	wait := !h.asked(cfg)
	for _, l := range locals {
		if l.State == PlaceOn && l.Extension.Manifest.Code() {
			h.placedGuest(cfg, l).ensure(h.ctx, wait)
		}
	}
}

// ask prompts the user once for a project extension needing approval, or records a deferral notice in unattended runs.
func (h *Extensions) ask(env *tools.Env, l *Local) {
	key := env.Config.Profile() + "|" + l.Found.Dir + "|" + l.Digest
	h.projects.mu.Lock()
	if h.projects.asking == nil {
		h.projects.asking = map[string]chan struct{}{}
	}
	if waiting, ok := h.projects.asking[key]; ok {
		h.projects.mu.Unlock()
		<-waiting
		return
	}
	done := make(chan struct{})
	h.projects.asking[key] = done
	h.projects.mu.Unlock()
	defer func() {
		h.projects.mu.Lock()
		delete(h.projects.asking, key)
		h.projects.mu.Unlock()
		close(done)
	}()
	cfg := env.Config
	title := l.Extension.Title()
	unasked := func(why string) {
		h.projects.mu.Lock()
		if h.projects.unasked == nil {
			h.projects.unasked = map[placeKey]string{}
		}
		h.projects.unasked[placeKey{cfg.Profile(), l.Found.Dir}] = why
		h.projects.mu.Unlock()
		log.Warn().Str("extension", l.Extension.Name).Str("project", l.Extension.Place).Str("profile", cfg.Profile()).Msg(why)
		h.changed(cfg.Profile())
	}
	if env.Gate == nil {
		unasked("Unattended run cannot prompt for approval, so " + title + " stays disabled until approved with /extensions project allow " +
			l.Extension.Name + ".")
		return
	}
	description := "Allow project extension " + title
	if l.State == PlaceChanged {
		description = "Re-allow modified project extension " + title
	}
	ctx := context.WithoutCancel(h.ctx)
	err := env.Gate(ctx, tools.Gate{Key: "extensions:project:" + l.Identity + ":" + l.Digest, Description: description,
		Target: strings.Join(h.PlaceReview(ctx, cfg, l), "\n"), Strict: true,
		Subject: "Project extension " + title + " at " + l.Extension.Place, Noun: "project extensions",
		Advice:     "Approve it with /extensions project allow " + l.Extension.Name + " once you trust the project.",
		Blocked:    "Project extension " + title + " is waiting for approval and stays disabled in this run.",
		Unanswered: "Project extension " + title + " is waiting for approval and stays disabled."})
	refusal, refused := errors.AsType[*tools.Refusal](err)
	switch {
	case err == nil:
		if err := h.agree(cfg, l, true); err != nil {
			log.Warn().Err(err).Str("extension", l.Extension.Name).Msg("Failed to save project extension approval")
		}
	case refused && refusal.Outcome == "denied":
		if err := h.agree(cfg, l, false); err != nil {
			log.Warn().Err(err).Str("extension", l.Extension.Name).Msg("Failed to save project extension denial")
		}
	default:
		unasked("Approval prompt for " + title + " went unanswered, so it stays disabled until approved with /extensions project allow " +
			l.Extension.Name + ".")
	}
}

// work updates the last-active timestamp for profile and project root.
func (h *Extensions) work(profile, root string) {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if h.projects.worked == nil {
		h.projects.worked = map[placeKey]time.Time{}
	}
	h.projects.worked[placeKey{profile, root}] = time.Now()
}

// placedGuest returns the Guest for an approved project extension, recreating it if the directory digest changed.
func (h *Extensions) placedGuest(cfg *config.Config, l *Local) *Guest {
	key := placeKey{cfg.Profile(), l.Found.Dir}
	h.projects.mu.Lock()
	if h.projects.guests == nil {
		h.projects.guests = map[placeKey]*Guest{}
	}
	guest := h.projects.guests[key]
	if guest != nil && guest.extension.Record.Digest == l.Digest {
		h.projects.mu.Unlock()
		return guest
	}
	old := guest
	guest = &Guest{host: h, profile: cfg.Profile(), extension: l.Extension}
	h.projects.guests[key] = guest
	h.projects.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	// Refresh the idle sweep timer for active project extensions.
	h.rouse()
	return guest
}

// Placed returns all currently running project-local extension guests for profile sorted by name.
func (h *Extensions) Placed(profile string) []*Guest {
	var out []*Guest
	for _, guest := range h.placedGuests() {
		if guest.profile == profile && guest.Running() {
			out = append(out, guest)
		}
	}
	slices.SortFunc(out, func(a, b *Guest) int { return strings.Compare(a.extension.Name, b.extension.Name) })
	return out
}

// placedGuests returns a snapshot of all project-local Guest handles.
func (h *Extensions) placedGuests() []*Guest {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	out := make([]*Guest, 0, len(h.projects.guests))
	for _, guest := range h.projects.guests {
		out = append(out, guest)
	}
	return out
}

// Serves reports whether g's registrations apply to a session in cfg's profile and working folder.
// Project extensions apply only inside their project root and override profile extensions of the same name there.
func (g *Guest) Serves(cfg *config.Config, folder string) bool {
	if cfg == nil || cfg.Profile() != g.profile {
		return false
	}
	if place := g.extension.Place; place != "" {
		if folder == "" || !fsx.Within(fsx.Resolved(folder), place) {
			return false
		}
		g.host.work(g.profile, place)
		return true
	}
	if folder == "" {
		return true
	}
	resolved := fsx.Resolved(folder)
	for _, placed := range g.host.PlacedOn(cfg) {
		if placed.Name == g.extension.Name && fsx.Within(resolved, placed.Place) {
			return false
		}
	}
	return true
}

// stopPlace stops the project-local guest at dir for profile.
func (h *Extensions) stopPlace(profile, dir string) {
	h.projects.mu.Lock()
	guest := h.projects.guests[placeKey{profile, dir}]
	delete(h.projects.guests, placeKey{profile, dir})
	h.projects.mu.Unlock()
	if guest != nil {
		guest.Stop()
		h.changed(profile)
	}
}

// stopPlaced stops all project-local guests for profile, or for all profiles if profile is empty.
func (h *Extensions) stopPlaced(profile string) []error {
	h.projects.mu.Lock()
	var gone []*Guest
	for key, guest := range h.projects.guests {
		if profile == "" || key.profile == profile {
			gone = append(gone, guest)
			delete(h.projects.guests, key)
		}
	}
	h.projects.mu.Unlock()
	var errs []error
	for _, guest := range gone {
		errs = append(errs, guest.Stop())
	}
	return errs
}

// placesDue returns the earliest idle expiration time among running project extensions.
func (h *Extensions) placesDue() (time.Time, bool) {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	var first time.Time
	for key, guest := range h.projects.guests {
		cfg := h.Config(key.profile)
		at := h.projects.worked[placeKey{key.profile, guest.extension.Place}].Add(cfg.GetDuration(extensionsconfig.ProjectIdle))
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	return first, !first.IsZero()
}

// sweepPlaces stops project extension code for projects that were idle longer than the profile's idle time
func (h *Extensions) sweepPlaces() {
	h.projects.mu.Lock()
	var idle []placeKey
	for key, guest := range h.projects.guests {
		cfg := h.Config(key.profile)
		if time.Since(h.projects.worked[placeKey{key.profile, guest.extension.Place}]) > cfg.GetDuration(extensionsconfig.ProjectIdle) {
			idle = append(idle, key)
		}
	}
	h.projects.mu.Unlock()
	for _, key := range idle {
		h.stopPlace(key.profile, key.dir)
	}
}

// released stops project extension processes when the last active session in that project closes or is deleted.
func (h *Extensions) released(ctx context.Context, session string) {
	placed := h.placedGuests()
	if len(placed) == 0 {
		return
	}
	byProfile := map[string][]*Guest{}
	for _, guest := range placed {
		byProfile[guest.profile] = append(byProfile[guest.profile], guest)
	}
	for profile, guests := range byProfile {
		cfg := h.Config(profile)
		store, err := h.sessions.Of(cfg)
		if err != nil {
			continue
		}
		gone, err := store.Get(ctx, session)
		if err != nil || gone.GetProfile() != profile || gone.GetDirectory() == "" {
			continue
		}
		root := places.Root(gone.GetDirectory())
		others, _, err := store.List(ctx, &sessionsv1.Filter{Profile: profile, Directory: root, Limit: 50,
			ActiveAfter: timestamppb.New(time.Now().Add(-cfg.GetDuration(extensionsconfig.ProjectIdle)))})
		if err != nil {
			continue
		}
		if slices.ContainsFunc(others, func(s *sessionsv1.Session) bool { return s.GetId() != session && s.GetEnded() == nil }) {
			continue
		}
		for _, guest := range guests {
			if guest.extension.Place == root {
				h.stopPlace(profile, guest.extension.Dir)
			}
		}
	}
}

// placeSetting returns a project extension setting from its saved agreement or its manifest default.
func (h *Extensions) placeSetting(cfg *config.Config, e *Extension, key string) (*protocolv1.Setting, error) {
	if _, err := settingKey(e.Name, key); err != nil {
		return nil, err
	}
	for _, a := range h.Agreements(cfg) {
		if a.Dir == e.Dir {
			if value, ok := a.Settings[key]; ok {
				shown, err := structpb.NewValue(plain(value))
				return &protocolv1.Setting{Set: true, Value: shown}, err
			}
		}
	}
	if e.Manifest != nil {
		if at := slices.IndexFunc(e.Manifest.Settings, func(s SettingSpec) bool { return s.Key == key }); at >= 0 {
			shown, err := structpb.NewValue(plain(setting(e.Name, e.Manifest.Settings[at]).DefaultValue()))
			return &protocolv1.Setting{Set: true, Value: shown}, err
		}
	}
	return &protocolv1.Setting{}, nil
}

// SetPlaceSetting persists a project extension setting in its agreement record, or resets it to default when value is nil.
func (h *Extensions) SetPlaceSetting(cfg *config.Config, e *Extension, key string, value any) error {
	if _, err := settingKey(e.Name, key); err != nil {
		return err
	}
	if referencing(value) {
		return wire.Denied("Settings stored by %s cannot contain ${...} variable references.", e.Name)
	}
	if e.Manifest != nil && value != nil {
		if at := slices.IndexFunc(e.Manifest.Settings, func(s SettingSpec) bool { return s.Key == key }); at >= 0 {
			checked, err := setting(e.Name, e.Manifest.Settings[at]).Check(value)
			if err != nil {
				return err
			}
			value = checked
		}
	}
	found := false
	err := h.agreeing(cfg, func(agreements []Agreement) []Agreement {
		for i := range agreements {
			if agreements[i].Dir != e.Dir {
				continue
			}
			found = true
			if agreements[i].Settings == nil {
				agreements[i].Settings = map[string]any{}
			}
			if value == nil {
				delete(agreements[i].Settings, key)
			} else {
				agreements[i].Settings[key] = plain(value)
			}
		}
		return agreements
	})
	if err == nil && !found {
		return fmt.Errorf("project extension %s is not approved yet; approve it before saving settings", e.Name)
	}
	return err
}

// placeFrame handles GetSetting and SetSetting frames for project extensions against their agreement records.
func (g *Guest) placeFrame(cfg *config.Config, frame *protocolv1.Frame) (proto.Message, bool, error) {
	e := g.extension
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_GetSetting:
		answer, err := g.host.placeSetting(cfg, e, body.GetSetting.GetKey())
		return answer, true, err
	case *protocolv1.Frame_SetSetting:
		var value any
		if v := body.SetSetting.GetValue(); v != nil {
			value = v.AsInterface()
		}
		return nil, true, g.host.SetPlaceSetting(cfg, e, body.SetSetting.GetKey(), value)
	}
	return nil, false, nil
}

// PlaceSetting describes a project extension setting for display and editing.
type PlaceSetting struct {
	Key, Title, About string
	// Formatted display value and editable input string.
	Value, Typed string
	// True if overridden in the saved agreement rather than using the default.
	Kept bool
}

// PlaceSettings returns declared settings for a project extension with their current values.
func (h *Extensions) PlaceSettings(l *Local) []PlaceSetting {
	m := l.Extension.Manifest
	if m == nil {
		return nil
	}
	var kept map[string]any
	if l.Agreed != nil {
		kept = l.Agreed.Settings
	}
	var out []PlaceSetting
	for _, spec := range m.Settings {
		declared := setting(l.Extension.Name, spec)
		value, ok := kept[spec.Key]
		if !ok {
			value = declared.DefaultValue()
		}
		out = append(out, PlaceSetting{Key: spec.Key, Title: declared.Title, About: declared.About, Value: declared.Say(value),
			Typed: typedOf(declared, value), Kept: ok})
	}
	return out
}

// typedOf formats a setting value into editable text matching ReadPlaceSetting.
func typedOf(declared config.Setting, value any) string {
	if value == nil {
		return ""
	}
	switch declared.Kind() {
	case config.Toggle:
		if on, ok := value.(bool); ok && on {
			return "on"
		}
		return "off"
	case config.Duration:
		unit := declared.Unit
		if unit <= 0 {
			unit = time.Second
		}
		if length, ok := config.Length(value, unit); ok {
			// Format 1h0m0s as 1h and 10m0s as 10m.
			said := length.String()
			if strings.HasSuffix(said, "m0s") {
				said = strings.TrimSuffix(said, "0s")
			}
			if strings.HasSuffix(said, "h0m") {
				said = strings.TrimSuffix(said, "0m")
			}
			return said
		}
	case config.List, config.Table:
		if items, ok := value.([]any); ok && declared.Kind() == config.List {
			if line, ok := listLine(declared, items); ok {
				return line
			}
		}
		if data, err := yaml.Marshal(value); err == nil {
			var flow yaml.Node
			if yaml.Unmarshal(data, &flow) == nil && len(flow.Content) > 0 {
				flow.Content[0].Style = yaml.FlowStyle
				if line, err := yaml.Marshal(flow.Content[0]); err == nil {
					return strings.TrimSpace(string(line))
				}
			}
		}
	}
	return fmt.Sprint(value)
}

// listLine formats list items onto a single editable line if the setting's Split rules round-trip them cleanly.
func listLine(declared config.Setting, items []any) (string, bool) {
	texts := make([]string, len(items))
	for i, item := range items {
		text, ok := item.(string)
		if !ok {
			return "", false
		}
		texts[i] = text
	}
	var line string
	switch declared.Split {
	case config.SplitArgs:
		line = strs.Quote(texts...)
	case config.SplitLines:
		if len(texts) > 1 {
			return "", false
		}
		line = strings.Join(texts, "")
	default:
		line = strings.Join(texts, ", ")
	}
	if back, ok := declared.Listed(line); !ok || !reflect.DeepEqual(back, items) {
		return "", false
	}
	return line, true
}

// ReadPlaceSetting parses user input text according to the project extension setting's declared type, returning nil when empty to reset to default.
func (h *Extensions) ReadPlaceSetting(e *Extension, key, text string) (any, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	var spec *SettingSpec
	if e.Manifest != nil {
		if at := slices.IndexFunc(e.Manifest.Settings, func(s SettingSpec) bool { return s.Key == key }); at >= 0 {
			spec = &e.Manifest.Settings[at]
		}
	}
	if spec == nil {
		var value any
		if err := yaml.Unmarshal([]byte(text), &value); err != nil {
			return text, nil
		}
		return value, nil
	}
	declared := setting(e.Name, *spec)
	switch declared.Kind() {
	case config.Toggle:
		switch strings.ToLower(text) {
		case "on", "true", "yes", "1":
			return true, nil
		case "off", "false", "no", "0":
			return false, nil
		}
		return nil, fmt.Errorf("%s expects on or off.", declared.Title)
	case config.Text, config.Choice, config.Duration:
		return text, nil
	case config.List:
		if !strings.HasPrefix(text, "[") {
			items, _ := declared.Listed(text)
			return items, nil
		}
	}
	var value any
	if err := yaml.Unmarshal([]byte(text), &value); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %s", declared.Title, strs.Full(err.Error()))
	}
	return value, nil
}

// LocalAt returns the project extension matching dir within folder.
func (h *Extensions) LocalAt(cfg *config.Config, folder, dir string) (*Local, error) {
	locals, _ := h.Locals(cfg, folder)
	for _, l := range locals {
		if l.Found.Dir == dir {
			return l, nil
		}
	}
	return nil, errors.New("No project extension found at " + dir + " for " + folder + ".")
}

// PlacedOn returns active project extensions for cfg's profile with valid directory identity, digest, and permissions.
// Declarative parts (such as manifest prompt commands) apply in matching project sessions even before extension code starts, overriding
// profile extensions with the same name.
func (h *Extensions) PlacedOn(cfg *config.Config) []*Extension {
	if !ProjectsOn(cfg) || Safe(cfg) {
		return nil
	}
	profile := cfg.Profile()
	h.projects.mu.Lock()
	kept, ok := h.projects.allowed[profile]
	h.projects.mu.Unlock()
	if ok && time.Since(kept.at) < findFor {
		return kept.extensions
	}
	var out []*Extension
	for _, a := range h.Agreements(cfg) {
		if !a.On {
			continue
		}
		got := h.folders.get(a.Dir)
		if got.err != nil || got.manifest == nil || got.manifest.Name != a.Name || h.digestOf(a.Dir) != a.Digest {
			continue
		}
		if identity, err := places.Identity(a.Dir); err != nil || identity != a.Identity {
			continue
		}
		if who, err := places.Others(a.Dir); err != nil || who != "" {
			continue
		}
		out = append(out, &Extension{Name: a.Name, Dir: a.Dir, Place: a.Root, Manifest: got.manifest, On: true,
			Record: Record{Source: FromFolder, URL: a.Dir, Digest: a.Digest}})
	}
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if h.projects.allowed == nil {
		h.projects.allowed = map[string]placedOn{}
	}
	h.projects.allowed[profile] = placedOn{at: time.Now(), extensions: out}
	return out
}

// Approved returns every project extension approved for cfg's profile whose folder is still the one approved, as it reads now: turned on
// or off, unchanged or changed since it was approved and waiting to be approved again, and whether project extensions are turned on or
// icebath runs in safe mode, since each runs once the person turns it on, approves it again, or turns those on or safe mode off. Its
// Manifest is nil when it cannot be read, is not valid or names another extension. One that runs only where nobody else may write it
// is still approved while others may, since it runs again once that is mended.
func (h *Extensions) Approved(cfg *config.Config) []*Extension {
	var out []*Extension
	for _, a := range h.Agreements(cfg) {
		if !ValidName(a.Name) {
			continue
		}
		if identity, err := places.Identity(a.Dir); err != nil || identity != a.Identity {
			continue
		}
		e := &Extension{Name: a.Name, Dir: a.Dir, Place: a.Root}
		if got := h.folders.get(a.Dir); got.err == nil && got.manifest != nil && got.manifest.Name == a.Name {
			e.Manifest = got.manifest
		}
		out = append(out, e)
	}
	return out
}

// unsettle invalidates the active project extensions cache for profile.
func (h *Extensions) unsettle(profile string) {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	delete(h.projects.allowed, profile)
}

// RefusedPlaces returns recently skipped project extension directories and reasons for profile.
func (h *Extensions) RefusedPlaces(profile string) map[string]string {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	out := map[string]string{}
	for key, why := range h.projects.refused {
		if key.profile == profile {
			out[key.dir] = why
		}
	}
	return out
}

// Unasked returns pending unprompted project extension directories and reasons for profile.
func (h *Extensions) Unasked(profile string) map[string]string {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	out := map[string]string{}
	for key, why := range h.projects.unasked {
		if key.profile == profile {
			out[key.dir] = why
		}
	}
	return out
}
