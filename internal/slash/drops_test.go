package slash

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// registerFirst and registerSecond register commands from two functions, which the registry names as the owners of a clash.
func registerFirst(r *Registry, commands ...Command) { r.Register(stubRegistrant(commands)) }

func registerSecond(r *Registry, commands ...Command) { r.Register(stubRegistrant(commands)) }

// called returns the names of commands, in order.
func called(commands []Command) []string {
	var out []string
	for _, command := range commands {
		out = append(out, command.Name)
	}
	return out
}

// TestTheRegistryNamesBothOwnersOfAClash verifies that a name or an alias two commands claim is kept by the one registered first, and
// that the registry reports the other with both owners named: a whole command whose own name is taken, an alias that is taken, and a
// name that differs only in letter case or in "_" for "-", which Find would read as the same name.
func TestTheRegistryNamesBothOwnersOfAClash(t *testing.T) {
	cfg := testConfig(t)
	r := &Registry{}
	registerFirst(r, Command{Name: "export", Run: answer("Profile archive.")}, Command{Name: "reload-thing", Run: answer("Reloaded.")},
		Command{Name: "reload-skills", Aliases: []string{"reload_skills"}, Run: answer("Skills reloaded.")})
	registerSecond(r, Command{Name: "export", Run: answer("Sessions.")}, Command{Name: "save", Aliases: []string{"export", "keep"},
		Run: answer("Saved.")}, Command{Name: "Reload_Thing", Run: answer("Again.")})

	commands := r.Commands(cfg)
	if got, want := called(commands), []string{"export", "reload-thing", "reload-skills", "save"}; !slices.Equal(got, want) {
		t.Fatalf("Commands() = %v, want %v", got, want)
	}
	export, _, _ := r.Command(cfg, "/export")
	if said, err := export.Run(t.Context(), &Call{Config: cfg}); err != nil || said != "Profile archive." {
		t.Errorf("/export ran (%q, %v), want the command registered first", said, err)
	}
	save := commands[slices.IndexFunc(commands, func(c Command) bool { return c.Name == "save" })]
	if !slices.Equal(save.Aliases, []string{"keep"}) {
		t.Errorf("/save keeps the aliases %v, want only the one no other command holds", save.Aliases)
	}
	reload := commands[slices.IndexFunc(commands, func(c Command) bool { return c.Name == "reload-skills" })]
	if !slices.Equal(reload.Aliases, []string{"reload_skills"}) {
		t.Errorf("/reload-skills keeps the aliases %v, want its own spelling with \"_\" kept", reload.Aliases)
	}

	drops := r.Dropped(cfg)
	want := []Drop{
		{Name: "export", Command: "export", Owner: "internal/slash.registerSecond", Holder: "export",
			HolderOwner: "internal/slash.registerFirst"},
		{Name: "export", Command: "save", Owner: "internal/slash.registerSecond", Holder: "export", HolderOwner: "internal/slash.registerFirst"},
		{Name: "Reload_Thing", Command: "Reload_Thing", Owner: "internal/slash.registerSecond", Holder: "reload-thing",
			HolderOwner: "internal/slash.registerFirst"},
	}
	if !slices.Equal(drops, want) {
		t.Fatalf("Dropped() = %+v, want %+v", drops, want)
	}
	for _, drop := range drops {
		said := drop.String()
		if !drop.Defect() || !strings.Contains(said, "internal/slash.registerFirst") || !strings.Contains(said, "internal/slash.registerSecond") {
			t.Errorf("drop %+v is told as %q, want a defect naming both owners", drop, said)
		}
	}
	if got := drops[1].String(); got != "The alias /export of /save (registered by internal/slash.registerSecond) was left out: /export "+
		"(registered by internal/slash.registerFirst) holds it." {
		t.Errorf("the alias drop says %q", got)
	}

	// A snapshot keeps who registered what.
	if got := r.Snapshot().Dropped(cfg); !slices.Equal(got, want) {
		t.Errorf("Snapshot().Dropped() = %+v, want %+v", got, want)
	}
}

// TestSourcesKeepNamesInOrder verifies that icebath's own commands keep their names whatever was registered before them, then skills,
// extension commands, the profile's own commands (in any letter case) and project commands, and that only a lost name of icebath's own
// is a defect.
func TestSourcesKeepNamesInOrder(t *testing.T) {
	cfg := testConfig(t)
	r := &Registry{}
	registerFirst(r,
		Command{Name: "doctor", Skill: true, Run: answer("A skill.")},
		Command{Name: "review", Extra: true, Run: answer("An extension.")},
		Command{Name: "Status", Own: true, Run: answer("A quick command.")},
		Command{Name: "deploy", Folders: []string{"/work"}, Run: answer("A project command.")},
	)
	registerSecond(r,
		Command{Name: "doctor", Run: answer("Diagnosed.")},
		Command{Name: "status", Run: answer("Fine.")},
		Command{Name: "review", Skill: true, Run: answer("A reviewing skill.")},
		Command{Name: "deploy", Own: true, Run: answer("Your deploy.")},
	)
	if got, want := called(r.Commands(cfg)), []string{"doctor", "status", "review", "deploy"}; !slices.Equal(got, want) {
		t.Fatalf("Commands() = %v, want %v", got, want)
	}
	for _, line := range []string{"/doctor", "/status"} {
		command, _, _ := r.Command(cfg, line)
		if command.Source() != SourceIcebath {
			t.Errorf("%s calls a command from source %v, want icebath's own", line, command.Source())
		}
	}
	if review, _, _ := r.Command(cfg, "/review"); review.Source() != SourceSkill {
		t.Errorf("/review calls a command from source %v, want the skill", review.Source())
	}
	if deploy, _, _ := r.Command(cfg, "/deploy"); deploy.Source() != SourceOwn {
		t.Errorf("/deploy calls a command from source %v, want the profile's own", deploy.Source())
	}
	drops := r.Dropped(cfg)
	lost := map[string]Source{}
	for _, drop := range drops {
		if drop.Defect() {
			t.Errorf("drop %s is called a defect, but no command of icebath's own lost a name", drop)
		}
		lost[drop.Command] = drop.Source
	}
	wantLost := map[string]Source{"doctor": SourceSkill, "review": SourceExtension, "Status": SourceOwn, "deploy": SourceProject}
	if len(lost) != len(wantLost) {
		t.Fatalf("Dropped() = %+v, want one drop for each of %v", drops, wantLost)
	}
	for name, source := range wantLost {
		if got, ok := lost[name]; !ok || got != source {
			t.Errorf("the lost /%s comes from %v (reported %v), want %v", name, got, ok, source)
		}
	}
	if got := SourceSkill.Said("doctor") + " " + SourceIcebath.Said("doctor"); got != "the skill /doctor /doctor" {
		t.Errorf("Said = %q", got)
	}
}

// TestEveryDeclaredCommandTakesPartInFindingClashes verifies that a command whose Gate setting is off takes no name while it is off,
// so the other command runs, and that Dropped reports the clash all the same, as it does a command with no name and one with no Run.
func TestEveryDeclaredCommandTakesPartInFindingClashes(t *testing.T) {
	cfg := testConfig(t, config.Sections{{Key: "dropstest", Title: "Drops test", About: "Settings the drops tests read",
		Settings: []config.Setting{{Key: "dropstest.trace", Title: "Trace", About: "Turns the gated command on.", Default: false}}}})
	r := &Registry{}
	registerFirst(r, Command{Name: "trace", Gate: "dropstest.trace", Run: answer("Gated.")}, Command{Name: "", Run: answer("Nameless.")},
		Command{Name: "idle"})
	registerSecond(r, Command{Name: "trace", Run: answer("Always.")})

	trace, _, ok := r.Command(cfg, "/trace")
	if said, err := trace.Run(t.Context(), &Call{Config: cfg}); !ok || err != nil || said != "Always." {
		t.Errorf("/trace with its gated twin off ran (%q, %v, %v), want the other one", said, err, ok)
	}
	drops := r.Dropped(cfg)
	if len(drops) != 3 {
		t.Fatalf("Dropped() = %+v, want the nameless command, the one with no Run and the clash", drops)
	}
	if drops[0].Command != "" || !strings.HasPrefix(drops[0].String(), "A command registered by internal/slash.registerFirst has no name") {
		t.Errorf("the nameless command is reported as %+v: %s", drops[0], drops[0])
	}
	if drops[1].Command != "idle" || drops[1].Holder != "" || !strings.Contains(drops[1].String(), "has no Run of its own") {
		t.Errorf("the command with no Run is reported as %+v: %s", drops[1], drops[1])
	}
	if drops[2].Command != "trace" || drops[2].Owner != "internal/slash.registerSecond" ||
		drops[2].HolderOwner != "internal/slash.registerFirst" {
		t.Errorf("the clash with the gated command is reported as %+v", drops[2])
	}
}
