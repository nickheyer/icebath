package migrate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Outcome represents the result of importing or undoing a single item.
type Outcome struct {
	Key, Title string
	Kind       Kind
	// Summary of what happened, or the failure reason if Failed is true.
	Said   string
	Failed bool
}

// Result summarizes an import or undo operation.
type Result struct {
	// Import ID, target profile, pre-import snapshot ID, and directory of saved files.
	ID, Profile, Snapshot, Folder string
	Outcomes                      []Outcome
	// Count of failed items.
	Failed int
}

// Progress receives status lines and per-item outcomes during an import or undo.
type Progress func(line string, outcome *Outcome)

// Busy is returned when a source application is still running unless forced.
type Busy struct {
	Said string
}

func (b *Busy) Error() string { return b.Said }

// Context key for the current import directory.
type folderKey struct{}

// Returns the import directory from ctx, or empty if unset.
func folderIn(ctx context.Context) string {
	folder, _ := ctx.Value(folderKey{}).(string)
	return folder
}

// Acquires an in-process and file lock on the profile's import record.
func (m *Migrate) hold(cfg *config.Config) (func(), error) {
	path := recordPath(cfg)
	m.mu.Lock()
	if m.busy[path] {
		m.mu.Unlock()
		return nil, errors.New("Another import into this profile is running. Wait for it to finish, then try again.")
	}
	m.busy[path] = true
	m.mu.Unlock()
	free := func() {
		m.mu.Lock()
		delete(m.busy, path)
		m.mu.Unlock()
	}
	release, ok, err := fsx.TryLock(path + ".lock")
	if err != nil || !ok {
		free()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("Another icebath process is importing into this profile. Wait for it to finish, then try again.")
	}
	return func() {
		release()
		free()
	}, nil
}

// Apply executes the import plan into the target profile, taking a backup snapshot first if configured.
// If digest is non-empty, it rejects the import if the plan has changed.
func (m *Migrate) Apply(ctx context.Context, cfg *config.Config, ask Ask, digest string, say Progress) (Result, error) {
	if say == nil {
		say = func(string, *Outcome) {}
	}
	plan, err := m.Plan(ctx, cfg, ask)
	if err != nil {
		return Result{}, err
	}
	if digest != "" && digest != plan.Digest {
		return Result{}, errors.New("Nothing was imported because the plan changed. Review the plan and try again.")
	}
	if len(plan.Running) > 0 && !ask.Anyway {
		return Result{}, &Busy{Said: fmt.Sprintf("%s is running (%s), so nothing was imported. Stop it first, or import anyway.",
			plan.Source.Title, strings.Join(plan.Running, "; "))}
	}
	taken := plan.Taken()
	if len(taken) == 0 {
		return Result{Profile: plan.Profile}, nil
	}
	if plan.Made {
		say("Creating profile "+plan.Profile+"...", nil)
		if _, err := m.profiles.Create(profile.Request{Name: plan.Profile, NoCredentials: true, Launch: cfg.Profile()}); err != nil {
			return Result{}, err
		}
	}
	into := cfg.In(plan.Profile)
	release, err := m.hold(into)
	if err != nil {
		return Result{}, err
	}
	defer release()
	record, err := Read(into)
	if err != nil {
		return Result{}, err
	}
	// Mark earlier interrupted imports from the same source as done so this run imports only remaining items.
	for _, earlier := range record.Of(plan.Source.Name, plan.Place.Path) {
		if earlier.State == Running {
			earlier.State = Done
			record.put(earlier)
		}
	}
	imp := Import{ID: importID(record, plan.Source.Name), Source: plan.Source.Name, Title: plan.Source.Title, Place: plan.Place.Path,
		At: time.Now().UTC(), With: ask.With, Without: ask.Without, Preset: ask.Preset, Values: ask.Values, Parts: ask.Parts, Keys: ask.Keys,
		Settle: ask.Settle, State: Running, Things: map[string]Held{}}
	result := Result{ID: imp.ID, Profile: plan.Profile}
	if into.GetBool(migrateconfig.Snapshot) {
		say("Taking a snapshot of all profiles before importing...", nil)
		snapshot, err := m.backup.Snapshot(ctx, "before importing "+plan.Source.Title)
		if err != nil {
			return Result{}, fmt.Errorf("Failed to take a pre-import snapshot, so nothing was imported. %s Disable Backup before import "+
				"in /settings migrate to import without one.", strs.Sentence(err.Error()))
		}
		imp.Snapshot, result.Snapshot = snapshot, snapshot
	}
	for _, item := range plan.Items {
		switch {
		case item.Fit.State == Refused || item.Fit.State == Same && item.Again == First:
		case item.Comes():
			imp.Things[item.Thing.Key] = Held{Kind: item.Thing.Kind(), Title: item.Thing.Title, Digest: item.Thing.Sum()}
		case item.Again == Unchanged:
			imp.Things[item.Thing.Key] = Held{Kind: item.Thing.Kind(), Title: item.Thing.Title, Digest: item.Thing.Sum()}
		default:
			imp.Things[item.Thing.Key] = Held{Kind: item.Thing.Kind(), Title: item.Thing.Title, Digest: item.Thing.Sum(), Left: true}
		}
	}
	record.put(imp)
	if err := m.keep(into, record); err != nil {
		return Result{}, err
	}
	result.Folder = Folder(into, imp.ID)
	ctx = context.WithValue(ctx, folderKey{}, result.Folder)
	say(fmt.Sprintf("Importing %s from %s...", strs.Count(len(taken), "item"), plan.Source.Title), nil)
	for turn, item := range taken {
		outcome := m.land(ctx, into, item)
		held := imp.Things[item.Thing.Key]
		held.Turn = turn + 1
		if outcome.landed != nil {
			held.Landed = outcome.landed
		} else {
			held.Failed = outcome.Said
			result.Failed++
		}
		imp.Things[item.Thing.Key] = held
		result.Outcomes = append(result.Outcomes, outcome.Outcome)
		record.put(imp)
		if err := m.keep(into, record); err != nil {
			return result, err
		}
		said := outcome.Outcome
		say("", &said)
	}
	imp.State = Done
	record.put(imp)
	if err := m.keep(into, record); err != nil {
		return result, err
	}
	if err := m.report(into, plan, result); err != nil {
		say("Failed to write the import report: "+strs.Sentence(err.Error()), nil)
	}
	return result, nil
}

// Holds the outcome and recorded state of importing a single item.
type landing struct {
	Outcome
	landed *Landed
}

// Imports a single item via its registered lander, converting panics into item failures.
func (m *Migrate) land(ctx context.Context, cfg *config.Config, item Item) (out landing) {
	thing := item.Thing
	out.Outcome = Outcome{Key: thing.Key, Title: thing.Title, Kind: thing.Kind()}
	defer func() {
		if r := recover(); r != nil {
			out.Said, out.Failed, out.landed = fmt.Sprintf("Import panicked: %v.", r), true, nil
		}
	}()
	lander, ok := m.lander(thing.Kind())
	if !ok {
		out.Said, out.Failed = "No importer is registered for this item type.", true
		return out
	}
	landed, err := lander.Land(ctx, cfg, thing, item.Landing())
	if err != nil {
		out.Said, out.Failed = strs.Sentence(err.Error()), true
		return out
	}
	out.Said, out.landed = landed.Said, &landed
	return out
}

// Returns a unique import ID from the current UTC timestamp and source name.
func importID(record Record, source string) string {
	base := time.Now().UTC().Format("20060102T150405") + "-" + source
	id := base
	for n := 2; slices.ContainsFunc(record.Imports, func(i Import) bool { return i.ID == id }); n++ {
		id = base + "-" + strconv.Itoa(n)
	}
	return id
}

// Writes a Markdown summary of the import into the import directory.
func (m *Migrate) report(cfg *config.Config, plan Plan, result Result) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s imported into %s\n\n", plan.Source.Title, cfg.Profile())
	fmt.Fprintf(&b, "From %s, %s.\n", Where(plan.Place), time.Now().Format(time.DateTime))
	if result.Snapshot != "" {
		fmt.Fprintf(&b, "Pre-import snapshot: %s (/snapshot restore %s).\n", result.Snapshot, result.Snapshot)
	}
	b.WriteString("Undo this import with /migrate undo " + plan.Source.Name + ".\n")
	section := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		for _, line := range lines {
			b.WriteString("- " + line + "\n")
		}
	}
	var came, failed, left []string
	for _, outcome := range result.Outcomes {
		if outcome.Failed {
			failed = append(failed, outcome.Title+": "+outcome.Said)
		} else {
			came = append(came, outcome.Title+": "+outcome.Said)
		}
	}
	for _, item := range plan.Items {
		switch {
		case item.Fit.State == Refused:
			left = append(left, item.Thing.Title+": "+item.Fit.Why)
		case !item.Comes() && item.Fit.State == Differs:
			left = append(left, item.Thing.Title+": kept existing profile value ("+item.Fit.Held+")")
		case !item.Comes() && item.Thing.Secret && !item.Take && item.Again == First:
			left = append(left, item.Thing.Title+": skipped because keys were not included")
		}
	}
	section("Imported", came)
	section("Failed", failed)
	section("Skipped", left)
	section("Notes", plan.Notes)
	section("Not supported in icebath", plan.Left)
	return fsx.Write(filepath.Join(result.Folder, reportName), []byte(b.String()), 0o600)
}

// Markdown import report filename.
const reportName = "report.md"

// Where returns a human-readable source location for p.
func Where(p Place) string {
	if p.Path == "" {
		return p.Label
	}
	return filepath.Clean(p.Path)
}
