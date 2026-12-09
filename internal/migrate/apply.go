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

	"github.com/nickheyer/icebath/v2/internal/config"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One thing an import or an undo did, or could not do
type Outcome struct {
	Key, Title string
	Kind       Kind
	// What was done, a sentence. Why it failed for one that did
	Said   string
	Failed bool
}

// What came of an import or an undo
type Result struct {
	// Which import it was, the profile it came into, the snapshot taken before it and the folder of what it kept for the user
	ID, Profile, Snapshot, Folder string
	Outcomes                      []Outcome
	// Things that failed
	Failed int
}

// Told as an import or an undo goes: a line a user reads, or what came of one thing
type Progress func(line string, outcome *Outcome)

// Refusal of an import, or of putting a program's folder aside, while the program runs: done all the same once the user says so
type Busy struct {
	Said string
}

func (b *Busy) Error() string { return b.Said }

// Key of the context an import hands the host's own lander, the folder of the import
type folderKey struct{}

// Folder of the import going on, which the files kept for the user go in
func folderIn(ctx context.Context) string {
	folder, _ := ctx.Value(folderKey{}).(string)
	return folder
}

// Holds the record of the profile for one import or undo, refused while another holds it in this process or another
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
		return nil, errors.New("Another icebath is importing into this profile. Wait for it to end, then try again.")
	}
	return func() {
		release()
		free()
	}, nil
}

// Brings in what the plan of the ask takes, into the profile of the settings or the one the ask makes: the snapshot first when the
// settings ask for one, then each thing through the feature that takes it, the record written before the first and after each. A digest
// given is the plan the user saw, and the import is refused when the plan is no longer that one
func (m *Migrate) Apply(ctx context.Context, cfg *config.Config, ask Ask, digest string, say Progress) (Result, error) {
	if say == nil {
		say = func(string, *Outcome) {}
	}
	plan, err := m.Plan(ctx, cfg, ask)
	if err != nil {
		return Result{}, err
	}
	if digest != "" && digest != plan.Digest {
		return Result{}, errors.New("Nothing was imported because the plan changed since you saw it. Look at the plan again.")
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
		say("Making the profile "+plan.Profile+"...", nil)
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
	// An earlier import of the same setup that was cut short stands for what it brought in, and this one brings in the rest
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
		say("Taking a snapshot of every profile before anything changes...", nil)
		snapshot, err := m.backup.Snapshot(ctx, "before importing "+plan.Source.Title)
		if err != nil {
			return Result{}, fmt.Errorf("The snapshot taken before an import could not be taken, so nothing was imported. %s Turn Snapshot first "+
				"off in /settings migrate to import without one.", strs.Sentence(err.Error()))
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
	if err := write(into, record); err != nil {
		return Result{}, err
	}
	result.Folder = Folder(into, imp.ID)
	ctx = context.WithValue(ctx, folderKey{}, result.Folder)
	say(fmt.Sprintf("Bringing in %s from %s...", strs.Count(len(taken), "thing"), plan.Source.Title), nil)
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
		if err := write(into, record); err != nil {
			return result, err
		}
		said := outcome.Outcome
		say("", &said)
	}
	imp.State = Done
	record.put(imp)
	if err := write(into, record); err != nil {
		return result, err
	}
	if err := m.report(into, plan, result); err != nil {
		say("The import record could not be written: "+strs.Sentence(err.Error()), nil)
	}
	return result, nil
}

// What landing one thing came to, and what the record keeps of it
type landing struct {
	Outcome
	landed *Landed
}

// Lands one item through the feature that takes its kind, a panic of the feature said as the thing failing rather than ending the import
func (m *Migrate) land(ctx context.Context, cfg *config.Config, item Item) (out landing) {
	thing := item.Thing
	out.Outcome = Outcome{Key: thing.Key, Title: thing.Title, Kind: thing.Kind()}
	defer func() {
		if r := recover(); r != nil {
			out.Said, out.Failed, out.landed = fmt.Sprintf("icebath failed to bring it in: %v.", r), true, nil
		}
	}()
	lander, ok := m.lander(thing.Kind())
	if !ok {
		out.Said, out.Failed = "No icebath feature can import it.", true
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

// importID returns the id for a new import from the source: the UTC time and the source, with a number when the record already has that id
func importID(record Record, source string) string {
	base := time.Now().UTC().Format("20060102T150405") + "-" + source
	id := base
	for n := 2; slices.ContainsFunc(record.Imports, func(i Import) bool { return i.ID == id }); n++ {
		id = base + "-" + strconv.Itoa(n)
	}
	return id
}

// Writes the account of an import into its folder: what came, what failed and why, what was left, and what of the setup has no place here
func (m *Migrate) report(cfg *config.Config, plan Plan, result Result) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s brought into %s\n\n", plan.Source.Title, cfg.Profile())
	fmt.Fprintf(&b, "From %s, %s.\n", Where(plan.Place), time.Now().Format(time.DateTime))
	if result.Snapshot != "" {
		fmt.Fprintf(&b, "A snapshot of every profile was taken first: %s (/snapshot restore %s).\n", result.Snapshot, result.Snapshot)
	}
	b.WriteString("Take this import back with /migrate undo " + plan.Source.Name + ".\n")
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
			left = append(left, item.Thing.Title+": kept as this profile holds it ("+item.Fit.Held+")")
		case !item.Comes() && item.Thing.Secret && !item.Take && item.Again == First:
			left = append(left, item.Thing.Title+": a key, left because keys were not brought")
		}
	}
	section("Brought in", came)
	section("Failed", failed)
	section("Left out", left)
	section("To know", plan.Notes)
	section("No place in icebath", plan.Left)
	return fsx.Write(filepath.Join(result.Folder, reportName), []byte(b.String()), 0o600)
}

// Name of the account of an import in its folder
const reportName = "report.md"

// Where returns a setup's source location, in words.
func Where(p Place) string {
	if p.Path == "" {
		return p.Label
	}
	return filepath.Clean(p.Path)
}
