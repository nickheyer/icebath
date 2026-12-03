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

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/extensions/places"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// File of a profile's folder that keeps what the person said of the extensions of projects, with their settings
const trustFile = "project-extensions.json"

// How long what a session's folder was found to hold is kept before it is looked at again, and how long a digest of a folder's files
const (
	findFor   = 2 * time.Second
	digestFor = 2 * time.Second
)

// How an extension of a project stands for the sessions working there
const (
	// The person allowed it for its files as they are, and it is on
	PlaceOn = "on"
	// The person said no, or turned it off
	PlaceOff = "off"
	// Seen for the first time, waiting for the person's word
	PlaceWaiting = "waiting"
	// Its files changed since the person allowed it, so it waits for their word again
	PlaceChanged = "changed"
	// It can't load, such as a manifest that does not read
	PlaceBroken = "broken"
)

// What the person said of one extension of a project, kept in the profile's record by the identity of its folder: the files it was said of,
// by their digest, whether it is on, what it reaches, and its settings, which live here and never in the profile's settings file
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

// An extension of a project's folder as a session working there finds it
type Local struct {
	// The extension, its Place the root of the project
	Extension *Extension
	Found     places.Found
	// What tells its folder from every other and the digest of its files now
	Identity, Digest string
	State            string
	// Why it stands so, a sentence: why it can't load, or why it waits
	Why string
	// The profile installed an extension of its name, which it takes the place of in the sessions of the project
	Replaces bool
	// What the person said of it last, nil before they said anything
	Agreed *Agreement
}

// What the host keeps of the extensions of projects
type placing struct {
	mu sync.Mutex
	// Guests of extensions of projects, by profile and folder
	guests map[placeKey]*Guest
	// When a session of each profile last worked in each project, by its root
	worked map[placeKey]time.Time
	// Why extensions of a project wait without being asked, by profile and folder, such as a run nobody watches
	unasked map[placeKey]string
	// Questions of the person under way, by profile, folder and digest, which a second asking waits for
	asking map[string]chan struct{}
	// What a session's folder was found to hold lately, by profile and folder
	finds map[placeKey]placeFind
	// Digests of extensions' folders as last made, by folder
	digests map[string]placeDigest
	// Folders refused lately, by profile and folder, with why, which the doctor says
	refused map[placeKey]string
	// The extensions of projects in effect as last read, by profile
	allowed map[string]placedOn
}

// The extensions of projects of a profile in effect, and when they were read
type placedOn struct {
	at         time.Time
	extensions []*Extension
}

type placeKey struct{ profile, dir string }

// What a folder was found to hold, and when
type placeFind struct {
	at      time.Time
	found   []places.Found
	refused []places.Refused
}

// Digest of a folder's files, the stamp of the files it was made of and when it was made
type placeDigest struct {
	stamp, digest string
	at            time.Time
}

// Whether the profile loads the extensions projects keep, as the setting or alpha's variable says
func ProjectsOn(cfg *config.Config) bool {
	return cfg != nil && cfg.GetBool(extensionsconfig.Projects)
}

// Short name of a folder, which the data and log of an extension of a project are kept under
func placeID(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:6])
}

// The extensions of the project a session works in at the folder: each found in the project's folders of extensions, read, and said how it
// stands against what the person said of it; with the folders refused. None while the profile loads no extensions of projects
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

// What a session's folder holds of the extensions of its project, found again once what was found is older than a moment; the folders
// refused kept for the doctor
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

// One extension of a project's folder read and said how it stands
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
		l.State, l.Why = PlaceBroken, "Its folder is called "+f.Name+" but its manifest names it "+e.Manifest.Name+"."
	case e.Manifest.Code() && !slices.Contains(h.Forms(), e.Manifest.Runtime):
		l.State, l.Why = PlaceBroken, "It runs as "+e.Manifest.Runtime+", which this build of icebath can't run."
	case Older(e.Manifest.Icebath):
		l.State, l.Why = PlaceBroken, "It needs icebath "+e.Manifest.Icebath+" or newer."
	case l.Agreed == nil:
		l.State, l.Why = PlaceWaiting, h.unaskedWhy(cfg.Profile(), f.Dir, "It waits for your word, which a session working in the project "+
			"asks for.")
	case l.Agreed.Digest != l.Digest:
		l.State, l.Why = PlaceChanged, h.unaskedWhy(cfg.Profile(), f.Dir, "Its files changed since you allowed it, so it waits for your "+
			"word again.")
	case !l.Agreed.On:
		l.State, l.Why = PlaceOff, "You turned it off."
	default:
		l.State, e.On = PlaceOn, true
	}
	if e.Problem == "" && l.State == PlaceBroken {
		e.Problem = l.Why
	}
	return l
}

// Why an extension of a project waits, as the last run that worked there left it unasked, else the words given
func (h *Extensions) unaskedWhy(profile, dir, otherwise string) string {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if why := h.projects.unasked[placeKey{profile, dir}]; why != "" {
		return why
	}
	return otherwise
}

// Digest of the files of an extension's folder as an install takes it, made again once a file of it changed and at most every moment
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
	// A digest made while a file changed a moment ago is not kept, as a change right after it may keep the file's version and the
	// extension would run as allowed with files nobody allowed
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

// How the files of a folder stand: the path and version of each, its git folder left out, and whether every one is settled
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

// What the person said of the extensions of projects in the profile, in the order they said it
func (h *Extensions) Agreements(cfg *config.Config) []Agreement {
	var out []Agreement
	if data, err := os.ReadFile(filepath.Join(cfg.ProfileDir(cfg.Profile()), trustFile)); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// Changes what the profile keeps of the extensions of projects under its lock, the change answering whether to write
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

// Keeps what the person said of an extension of a project for its files as they are now, its settings kept from before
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

// Turns an extension of a project the person allowed on or off, or takes back what they said of it, by its folder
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
		return errors.New("Nothing was said of an extension at " + dir + " yet. Allow it first.")
	}
	h.unsettle(cfg.Profile())
	if !on {
		h.stopPlace(cfg.Profile(), dir)
	}
	h.changed(cfg.Profile())
	return err
}

// Forgets what the person said of an extension of a project, by its folder, so it asks again the next time a session works there; its
// code stops and its settings go
func (h *Extensions) ForgetPlace(cfg *config.Config, dir string) error {
	err := h.agreeing(cfg, func(agreements []Agreement) []Agreement {
		return slices.DeleteFunc(agreements, func(a Agreement) bool { return a.Dir == dir })
	})
	h.unsettle(cfg.Profile())
	h.stopPlace(cfg.Profile(), dir)
	h.changed(cfg.Profile())
	return err
}

// Allows an extension of a project the person reviewed, or keeps it off when on is false, for its files as they are now: the extension of
// the folder the session works in found again, so what is said of is what is there
func (h *Extensions) AllowPlace(cfg *config.Config, folder, dir string, on bool) error {
	locals, _ := h.Locals(cfg, folder)
	at := slices.IndexFunc(locals, func(l *Local) bool { return l.Found.Dir == dir })
	switch {
	case !ProjectsOn(cfg):
		return errors.New("This profile loads no extensions of projects. Turn on Project extensions in the settings of /extensions first.")
	case at < 0:
		return errors.New("No extension of the project at " + folder + " is at " + dir + ".")
	case locals[at].State == PlaceBroken:
		return errors.New(locals[at].Why)
	}
	return h.agree(cfg, locals[at], on)
}

// What a person reads before they allow an extension of a project: exactly what an install shows, what it takes the place of, what of it is
// left out in a project, and what the scan found
func (h *Extensions) PlaceReview(ctx context.Context, cfg *config.Config, l *Local) []string {
	m := l.Extension.Manifest
	if m == nil {
		return []string{l.Why}
	}
	lines := []string{strings.TrimSpace(cmp.Or(m.Title, m.Name)+" "+m.Version) + ", an extension the project at " + l.Extension.Place +
		" keeps in " + l.Found.Dir + "."}
	switch m.Runtime {
	case Program:
		lines = append(lines, "Runs as a program on this computer, with your access to it.")
	case Wasm:
		lines = append(lines, "Runs sealed inside icebath, reaching only what is listed here.")
	}
	lines = append(lines, h.Allows(m)...)
	if l.Replaces {
		lines = append(lines, "It takes the place of the extension "+m.Name+" you installed, in the sessions of this project.")
	}
	lines = append(lines, "Only the sessions working in this project get its tools, hooks, commands and prompt sections; what else it "+
		"brings is left out, and it is granted no request of trust.")
	for _, name := range h.hiddenCommands(cfg, l) {
		lines = append(lines, "Its command /"+name+" is a name a command of every session has, which comes first, so it is left out.")
	}
	if verdict, scanned, err := h.skills.Scan(ctx, cfg, l.Found.Dir, "community"); err == nil && scanned && verdict.Level != "safe" {
		lines = append(lines, "The scan of installs found something: "+strs.Line(verdict.Report))
	}
	return lines
}

// Names of the commands the manifest of the extension of a project ships, and those its code registered where it runs, that a command
// every session has holds first: those of the profile's extension it stands in place of aside, which run its own of their names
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

// Readies the extensions of the project a session works in as its tools are listed: each the person has not given their word for, or whose
// files changed since, asked of them in the session with what an install shows, strictly, whatever the mode of approvals; never asked of a
// run nobody watches, where it stays off and that is said; then those allowed started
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

// Asks the person of the session for their word on an extension of the project, once however many listings ask at once: yes allows it for
// its files as they are, no keeps it off, and a run nobody watches, a prompt that ran out of time or one refused unasked leaves it waiting,
// said in the log and on the Extensions screen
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
		unasked("A run nobody watches worked in the project, so " + title + " stays off until you allow it on the Extensions screen.")
		return
	}
	description := "Run the extension " + title + " this project keeps"
	if l.State == PlaceChanged {
		description = "Run the extension " + title + " of this project, whose files changed since you allowed it"
	}
	ctx := context.WithoutCancel(h.ctx)
	err := env.Gate(ctx, tools.Gate{Key: "extensions:project:" + l.Identity + ":" + l.Digest, Description: description,
		Target: strings.Join(h.PlaceReview(ctx, cfg, l), "\n"), Strict: true,
		Subject: "The extension " + title + " of the project at " + l.Extension.Place, Noun: "extensions of projects",
		Advice:     "Allow it on the Extensions screen once you trust the project.",
		Blocked:    "The extension " + title + " of this project waits for the person's word, so it stays off in this run.",
		Unanswered: "The extension " + title + " of this project waits for the person's word, so it stays off."})
	refusal, refused := errors.AsType[*tools.Refusal](err)
	switch {
	case err == nil:
		if err := h.agree(cfg, l, true); err != nil {
			log.Warn().Err(err).Str("extension", l.Extension.Name).Msg("What the person said of an extension of a project was not kept")
		}
	case refused && refusal.Outcome == "denied":
		if err := h.agree(cfg, l, false); err != nil {
			log.Warn().Err(err).Str("extension", l.Extension.Name).Msg("What the person said of an extension of a project was not kept")
		}
	default:
		unasked("Nobody answered whether " + title + " of the project may run, so it stays off until you allow it on the Extensions screen.")
	}
}

// Marks a project as worked in by a session of the profile now
func (h *Extensions) work(profile, root string) {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	if h.projects.worked == nil {
		h.projects.worked = map[placeKey]time.Time{}
	}
	h.projects.worked[placeKey{profile, root}] = time.Now()
}

// Guest of an extension of a project the person allowed, made the first time and made again once its files changed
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
	// The update loop sets its timer by the idle end of the projects running
	h.rouse()
	return guest
}

// Guests of extensions of projects of the profile whose code runs now, by name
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

// Every guest of an extension of a project the host made
func (h *Extensions) placedGuests() []*Guest {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	out := make([]*Guest, 0, len(h.projects.guests))
	for _, guest := range h.projects.guests {
		out = append(out, guest)
	}
	return out
}

// Whether what the guest registered belongs in a session of the settings' profile working in the folder: the profile's own extension's in
// every session but those of a project whose extension of its name stands in its place; a project's extension's only in the sessions
// working in that project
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

// Stops the guest of an extension of a project of the profile, by its folder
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

// Stops the guests of the extensions of projects of the profile, of every profile for none, as the host closes or the profile's folder
// moves or goes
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

// placesDue returns when the first running project's extensions reach their idle end, false while none runs.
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

// Ends the code of the extensions of projects no session worked in for the idle time of its profile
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

// Ends the code of the extensions of the project a session worked in once it was closed or deleted and no other session of its profile works
// there of late
func (h *Extensions) released(ctx context.Context, session string) {
	if len(h.placedGuests()) == 0 {
		return
	}
	store, err := h.sessions.Of(h.config)
	if err != nil {
		return
	}
	gone, err := store.Get(ctx, session)
	if err != nil || gone.GetDirectory() == "" {
		return
	}
	profile, root := gone.GetProfile(), places.Root(gone.GetDirectory())
	cfg := h.Config(profile)
	others, _, err := store.List(ctx, &sessionsv1.Filter{Profile: profile, Directory: root, Limit: 50,
		ActiveAfter: timestamppb.New(time.Now().Add(-cfg.GetDuration(extensionsconfig.ProjectIdle)))})
	if err != nil {
		return
	}
	if slices.ContainsFunc(others, func(s *sessionsv1.Session) bool { return s.GetId() != session && s.GetEnded() == nil }) {
		return
	}
	for _, guest := range h.placedGuests() {
		if guest.profile == profile && guest.extension.Place == root {
			h.stopPlace(profile, guest.extension.Dir)
		}
	}
}

// Setting of an extension of a project as its code reads it: what its record keeps, else the default its manifest declares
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

// Keeps a setting of an extension of a project in its record, checked by the setting its manifest declares when it declares one; a person's
// change and the code's own go the same way. A value nil goes back to its default
func (h *Extensions) SetPlaceSetting(cfg *config.Config, e *Extension, key string, value any) error {
	if _, err := settingKey(e.Name, key); err != nil {
		return err
	}
	if referencing(value) {
		return wire.Denied("A setting %s keeps can't hold ${…}, which reads a variable of the profile.", e.Name)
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
		return fmt.Errorf("Nothing was said of the extension %s of the project yet, so its settings are kept nowhere. Allow it first.", e.Name)
	}
	return err
}

// What the host answers of the settings of an extension of a project, which live in its record, and false for any other frame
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

// One setting of an extension of a project as a person reads it
type PlaceSetting struct {
	Key, Title, About string
	// What it holds in words, and as text a person types back to keep it as it is
	Value, Typed string
	// The person set it, else its default stands
	Kept bool
}

// The settings an extension of a project declares, each with what it holds: what its record keeps, else its default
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

// A value a setting holds as text a person types back to keep it: on or off, a length of time as 90s or 5m, a list as the line its Split
// reads back as its items, else as YAML on one line, a table as YAML on one line, any other as it is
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
			// 1h0m0s reads back as 1h, 10m0s as 10m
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

// The items of a list as the one line a person types back to keep them, which the list's Split reads as the same items: words and names
// with commas between, arguments as a shell writes them, and one line alone as itself; false for items no such line holds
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

// Text a person typed for a setting of an extension of a project, read as the setting its manifest declares takes it: on or off for a
// toggle, a number for a number, a length of time as 90s or 5m, a list as items split by its Split or as YAML, a table as YAML; nil for
// nothing typed, which puts back the default. The setting then checks what was read as it checks every value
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
		return nil, fmt.Errorf("%s takes on or off.", declared.Title)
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
		return nil, fmt.Errorf("%s can't be read: %s", declared.Title, strs.Full(err.Error()))
	}
	return value, nil
}

// The extension of the project a session works in at the folder, by its folder
func (h *Extensions) LocalAt(cfg *config.Config, folder, dir string) (*Local, error) {
	locals, _ := h.Locals(cfg, folder)
	for _, l := range locals {
		if l.Found.Dir == dir {
			return l, nil
		}
	}
	return nil, errors.New("No extension of the project at " + folder + " is at " + dir + ".")
}

// The extensions of projects in effect for the profile: each the person allowed and left on whose folder is the one they allowed, its files
// still those they allowed and no one else able to change them, read from its folder with its project as its Place. What of them needs
// no code, such as the prompts their manifests ship, the sessions of their projects have whether or not their code runs yet, and each
// stands in place of the profile's own extension of its name there. Read again once older than a moment, or once the person said something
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

// Has what is in effect of the extensions of projects of the profile read again the next time it is asked
func (h *Extensions) unsettle(profile string) {
	h.projects.mu.Lock()
	defer h.projects.mu.Unlock()
	delete(h.projects.allowed, profile)
}

// Folders of extensions of projects the profile's sessions met lately that were refused, with why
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

// Extensions of projects the profile's sessions met that wait without having been asked, by folder, with why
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
