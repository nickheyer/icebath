package terminal

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Profile of the test alone, the values held for it dropped when the test ends
func heldProfile(t *testing.T, name string) string {
	profile := "held-" + t.Name() + "-" + name
	t.Cleanup(func() { redact.Forget(profile) })
	return profile
}

// The text in pieces cut at up to cuts places chosen at random, each piece a byte at least
func splitAnywhere(rng *rand.Rand, text string, cuts int) []string {
	if len(text) < 2 {
		return []string{text}
	}
	at := rng.Perm(len(text) - 1)[:min(cuts, len(text)-1)]
	for i := range at {
		at[i]++
	}
	slices.Sort(at)
	var pieces []string
	from := 0
	for _, cut := range append(at, len(text)) {
		pieces = append(pieces, text[from:cut])
		from = cut
	}
	return pieces
}

// Text of a and b about n bytes long, with runs of ab that values starting ab repeat through
func abText(rng *rand.Rand, n int) string {
	var b strings.Builder
	for b.Len() < n {
		b.WriteString([]string{"a", "b", "ab", "abab"}[rng.IntN(4)])
	}
	return b.String()
}

// The pieces of four bytes of the value that the text holds
func fourByteLeaks(text, value string) []string {
	var out []string
	for i := 0; i+4 <= len(value); i++ {
		if strings.Contains(text, value[i:i+4]) {
			out = append(out, value[i:i+4])
		}
	}
	return out
}

// Host of terminals over a folder of the test's own
func heldHost(t *testing.T) *Terminal {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	base := config.New(dir)
	tm := New(base, hooks.New(base))
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		base.Close()
	})
	return tm
}

// Runner whose every command prints the output the test set, the wrapper's closing lines included, and ends once it is written
type scriptedRunner struct {
	output string
}

func (r *scriptedRunner) Run(context.Context, string, bool, time.Duration, *string) (Proc, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p := &endedProc{out: read, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		write.WriteString(r.output)
		write.Close()
	}()
	return p, nil
}

func (*scriptedRunner) Kill(Proc)          {}
func (*scriptedRunner) ForceKill(Proc)     {}
func (*scriptedRunner) Cleanup(bool) error { return nil }

// Process that ends once all of its output is written
type endedProc struct {
	out  *os.File
	done chan struct{}
}

func (p *endedProc) Poll() (int, bool) {
	select {
	case <-p.done:
		return 0, true
	default:
		return 0, false
	}
}

func (p *endedProc) Kill() error { return nil }

func (p *endedProc) Wait(time.Duration) (int, error) {
	<-p.done
	return 0, nil
}

func (p *endedProc) Output() *os.File { return p.out }
func (p *endedProc) Pid() int         { return 0 }

// Shell whose commands print what the runner is set to
func scriptedShell(t *testing.T) (*Shell, *scriptedRunner) {
	runner := &scriptedRunner{}
	return NewShell(&Spec{Terminal: heldHost(t)}, runner, ShellOptions{Backend: "scripted", Timeout: 30 * time.Second}), runner
}

// The closing lines the wrapper prints after a command: the statuses of its pipeline and the folder it ended in
func closingLines(s *Shell, dir string) string {
	return "\n" + s.pipeMarker + "0" + s.pipeMarker + "\n\n" + s.cwdMarker + dir + s.cwdMarker + "\n"
}

// Environment of a job that runs nowhere, whose kill reaches nothing
type quietEnv struct{ Environment }

func (quietEnv) Execute(context.Context, string, Exec) (*Result, error) { return &Result{}, nil }

// Output fed in pieces split anywhere reads, once it ended, as the whole text masked at once, in a job and in a kept window alike: a
// value that is the start of a longer one (a password reused with a suffix) is held whole until the longer one can no longer complete,
// and the end held at the exit is kept. Vault fills and secret sources mix, the longest first
func TestOutputSplitAnywhereReadsAsTheWholeTextMasked(t *testing.T) {
	profile := heldProfile(t, "split")
	PublishSudo(profile, "hunter2")
	redact.Publish(profile, redact.SourcesOrigin, map[string]string{"DB_PASSWORD": "hunter2-Prod-DB!"}, redact.Least)
	redact.Fill(profile, "vault-hunter2-key")
	words := []string{"conn=", "hunter2", "hunter2-Prod-DB!", "hunter2-Pro", " ", "h", "-", "vault-hunter2-key", "vault-"}
	rng := rand.New(rand.NewPCG(7, 7))
	for range 300 {
		var b strings.Builder
		for range 1 + rng.IntN(8) {
			b.WriteString(words[rng.IntN(len(words))])
		}
		text := b.String()
		want := Exact(profile, text)
		pieces := splitAnywhere(rng, text, 3)
		j := newJob("proc_split", "split", profile)
		c := newCollector(1<<20, "", profile, nil, nil)
		for _, piece := range pieces {
			j.addIfRunning(piece)
			c.add(piece)
		}
		j.mu.Lock()
		j.markExited(ptr(0), "exited", "")
		j.mu.Unlock()
		if j.output != want {
			t.Fatalf("%q fed to a job as %q reads %q, not %q", text, pieces, j.output, want)
		}
		if got := c.render("", true); got != want {
			t.Fatalf("%q fed to a window as %q reads %q, not %q", text, pieces, got, want)
		}
	}
}

// Values that overlap themselves and each other, in text split anywhere, are masked as the whole text masks them
func TestOverlappingValuesSplitAnywhereReadAsTheWholeTextMasked(t *testing.T) {
	profile := heldProfile(t, "overlap")
	for _, value := range []string{"abab", "bbaab", "aababa", "ababbab", "abaababaab"} {
		PublishSudo(profile, value)
	}
	rng := rand.New(rand.NewPCG(5, 9))
	for range 2000 {
		text := abText(rng, 1+rng.IntN(80))
		pieces := splitAnywhere(rng, text, 1+rng.IntN(6))
		s := newScrubber(profile)
		var out strings.Builder
		for _, piece := range pieces {
			out.WriteString(s.feed(piece))
		}
		out.WriteString(s.flush())
		if want := Exact(profile, text); out.String() != want {
			t.Fatalf("%q fed as %q reads %q, not %q", text, pieces, out.String(), want)
		}
	}
}

// A value that overlaps itself, printed again and again, keeps what is held back under twice the longest value
func TestASelfOverlappingValueHoldsLittle(t *testing.T) {
	profile := heldProfile(t, "repeat")
	PublishSudo(profile, "hunter2")
	redact.Publish(profile, redact.SourcesOrigin, map[string]string{"DB_PASSWORD": "hunter2-Prod-DB!"}, redact.Least)
	PublishSudo(profile, "12341234")
	j := newJob("proc_repeat", "repeat", profile)
	most := 0
	for range 100 {
		j.addIfRunning("1234")
		most = max(most, len(j.scrub.held()))
	}
	if most >= 2*len("hunter2-Prod-DB!") {
		t.Fatalf("as much as %d bytes were held back", most)
	}
	j.mu.Lock()
	j.markExited(ptr(0), "exited", "")
	j.mu.Unlock()
	if want := Exact(profile, strings.Repeat("1234", 100)); j.output != want {
		t.Fatalf("the repeated value reads %q, not %q", j.output, want)
	}
}

// The end of a text held back is its longest end that is a proper start of a value, as trying every end finds it, past the probe's misses
// too
func TestTheHeldEndIsTheLongestStartOfAValue(t *testing.T) {
	longest := func(text, value string, least int) int {
		for n := min(len(value)-1, len(text)); n > least; n-- {
			if strings.HasPrefix(value, text[len(text)-n:]) {
				return n
			}
		}
		return 0
	}
	cases := [][2]string{
		{strings.Repeat("ab", 60) + "b", strings.Repeat("ab", 40) + "bb"},
		{strings.Repeat("ab", 60) + "c", strings.Repeat("ab", 40) + "ax"},
		{strings.Repeat("ab", 100), strings.Repeat("ab", 20) + "c" + strings.Repeat("ab", 60)},
		{"stage hun", "hunter2"},
		{"1234123", "12341234"},
		{"x", "y"},
		{"", "value"},
	}
	rng := rand.New(rand.NewPCG(11, 3))
	for range 2000 {
		cases = append(cases, [2]string{abText(rng, 1+rng.IntN(160)), abText(rng, 2+rng.IntN(100))})
	}
	for _, c := range cases {
		text, value := c[0], c[1]
		for _, least := range []int{0, 3, 17} {
			if got, want := prefixEnd(text, value, least, map[string]int{}), longest(text, value, least); got != want {
				t.Fatalf("the end of %q held for %q past %d is %d bytes, not %d", text, value, least, got, want)
			}
		}
	}
}

// A snapshot of a stream that goes on leaves out the end held back, which the reader that takes the stream over gets raw, and the final
// render masks the value that end began
func TestASnapshotLeavesTheHeldEndOut(t *testing.T) {
	profile := heldProfile(t, "snapshot")
	PublishSudo(profile, "hunter2")
	c := newCollector(1000, "", profile, []string{"__MARK__"}, nil)
	c.add("stage hun")
	if got := c.render("", false); got != "stage " {
		t.Fatalf("the snapshot reads %q", got)
	}
	if held := c.held(); held != "hun" {
		t.Fatalf("the snapshot held back %q", held)
	}
	c.add("ter2 done\n")
	if got, want := c.render("", true), "stage "+redact.SourceMark+" done\n"; got != want {
		t.Fatalf("the output reads %q, not %q", got, want)
	}
}

// A killed job's receipt keeps the end of its output the scrubber held, the start of a value perhaps
func TestAKilledJobKeepsTheEndItsScrubberHeld(t *testing.T) {
	profile := heldProfile(t, "kill")
	PublishSudo(profile, "hunter2")
	tm := heldHost(t)
	j := newJob("proc_held", "printf 'stage hun'; sleep 30", profile)
	j.env, j.Pid = quietEnv{}, 4242
	tm.Jobs.mu.Lock()
	tm.Jobs.insertRunning(j)
	tm.Jobs.mu.Unlock()
	j.add("stage hun")
	if held := j.scrub.held(); held != "hun" {
		t.Fatalf("the scrubber holds %q", held)
	}
	report := tm.Jobs.Kill(context.Background(), nil, "", j.ID, "", false)
	if report.Status != "killed" || report.Output == nil || *report.Output != "stage hun" {
		t.Fatalf("the kill answered %+v", report)
	}
}

// Text over the cap has the values held for the profile masked before it is cut, so no piece of one survives the cut, and is kept whole
// when that brings it under the cap. Text under the cap is left as it is
func TestTruncateMasksHeldValuesBeforeItCuts(t *testing.T) {
	profile := heldProfile(t, "truncate")
	password := "Hunter2-typed-sudo-pw"
	PublishSudo(profile, password)
	// Copies back to back at three paddings put a head or tail cut at least four bytes into one
	for _, pad := range []int{0, 7, 14} {
		got := Truncate(profile, strings.Repeat(" ", pad)+strings.Repeat(password, 300), 2000, "")
		if !strings.Contains(got, "TRUNCATED") {
			t.Fatalf("the text was not cut: %q", got)
		}
		if leaked := fourByteLeaks(got, password); len(leaked) > 0 {
			t.Fatalf("pieces %q of the password survive padding %d", leaked, pad)
		}
	}
	long := strings.Repeat("k", 100)
	redact.Fill(profile, long)
	if got, want := Truncate(profile, "key="+long, 50, ""), Exact(profile, "key="+long); got != want || strings.Contains(got, "TRUNCATED") {
		t.Fatalf("text that fits once masked reads %q, not %q", got, want)
	}
	under := "under the cap " + password
	if got := Truncate(profile, under, 2000, ""); got != under {
		t.Fatalf("text under the cap reads %q", got)
	}
}

// The password piped to sudo is masked for its profile alone, outlives a re-pull of the secret sources that applies nothing, and every
// distinct password stays masked. A short typed one is masked while a short source value stays readable, as the source floor holds
func TestThePipedSudoPasswordIsHeldForItsProfile(t *testing.T) {
	profile, other := heldProfile(t, "piped"), heldProfile(t, "other")
	PublishSudo(profile, "Configured-env-sudo-pw")
	redact.Publish(profile, redact.SourcesOrigin, map[string]string{}, redact.Least)
	if got := Exact(profile, "leftover: Configured-env-sudo-pw"); strings.Contains(got, "Configured-env-sudo-pw") {
		t.Fatalf("the password reads %q after the sources were pulled again", got)
	}
	if got := Exact(other, "Configured-env-sudo-pw"); got != "Configured-env-sudo-pw" {
		t.Fatalf("another profile masks the password: %q", got)
	}
	PublishSudo(profile, "Configured-env-sudo-px")
	if got := Exact(profile, "Configured-env-sudo-pw Configured-env-sudo-px"); got != redact.SourceMark+" "+redact.SourceMark {
		t.Fatalf("two passwords read %q", got)
	}
	for _, typed := range []string{"hunter2", "t00r!"} {
		short := heldProfile(t, typed)
		PublishSudo(short, typed)
		redact.Publish(short, redact.SourcesOrigin, map[string]string{"API_TOKEN": "abc1234"}, redact.Least)
		if got, want := Exact(short, typed+"\nabc1234"), redact.SourceMark+"\nabc1234"; got != want {
			t.Fatalf("typed %q reads %q, not %q", typed, got, want)
		}
	}
}

// The window's cuts leave no piece of a password a command printed again and again
func TestNoPieceOfAPasswordOutlivesTheWindowsCuts(t *testing.T) {
	s, runner := scriptedShell(t)
	profile := heldProfile(t, "cap")
	password := "Hunter2-typed-sudo-pw"
	PublishSudo(profile, password)
	for _, pad := range []int{0, 7, 14} {
		runner.output = strings.Repeat(" ", pad) + strings.Repeat(password, 300) + closingLines(s, "/work")
		result, err := s.Execute(context.Background(), "cat", Exec{Limit: 2000, Profile: profile})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(result.Output, "TRUNCATED") {
			t.Fatalf("the output was not cut: %q", result.Output)
		}
		if leaked := fourByteLeaks(result.Output, password); len(leaked) > 0 {
			t.Fatalf("pieces %q of the password survive padding %d: %q", leaked, pad, result.Output)
		}
		if result.Cwd != "/work" || !slices.Equal(result.Pipeline, []int{0}) {
			t.Fatalf("the command ended in %q with statuses %v", result.Cwd, result.Pipeline)
		}
	}
}

// A password inside the folder a command ended in does not lose the folder: its line is cut out of the raw output, even one longer than
// the window's tail, and a folder ending in a space keeps it. A marker in the command's own output stays output
func TestAPasswordInTheFolderDoesNotLoseIt(t *testing.T) {
	s, runner := scriptedShell(t)
	profile := heldProfile(t, "cwd")
	PublishSudo(profile, "sudo")
	project := "/work/sudo-project"
	deep := project + strings.Repeat("/sudo-"+strings.Repeat("d", 200), 3)
	for _, c := range []struct{ dir, noise string }{{project, ""}, {deep, strings.Repeat("x", 3000)}, {"/work/sudo dir ", "sudo\n"}} {
		runner.output = c.noise + closingLines(s, c.dir)
		result, err := s.Execute(context.Background(), "cd", Exec{Limit: 1000, Profile: profile})
		if err != nil {
			t.Fatal(err)
		}
		if result.Cwd != c.dir || s.Cwd() != c.dir {
			t.Fatalf("the command ended in %q, not %q", result.Cwd, c.dir)
		}
		if strings.Contains(result.Output, "__ICEBATH_") || strings.Contains(result.Output, "sudo") {
			t.Fatalf("the output reads %q", result.Output)
		}
		if !slices.Equal(result.Pipeline, []int{0}) {
			t.Fatalf("the statuses read %v", result.Pipeline)
		}
	}
	// This shell's marker in the command's own output: a pair across lines and an opener the output ends in are ordinary output, and the
	// real lines still count
	printed := "a\n" + s.cwdMarker + " hidden\nline2 " + s.cwdMarker + "\nb\n" + s.cwdMarker + "/home/te"
	runner.output = printed + closingLines(s, project)
	result, err := s.Execute(context.Background(), "printf", Exec{Limit: 1000, Profile: profile})
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != printed || result.Cwd != project {
		t.Fatalf("the output reads %q and the command ended in %q", result.Output, result.Cwd)
	}
}

// sudo's messages are read in the raw output beside the masked one: a password that is a word of a message can hide it in the masked
// output, and the phrase seen raw still tells the detectors. A message in the omitted middle of the output is not shown, so it does not
// count
func TestSudoMessagesAreReadRaw(t *testing.T) {
	s, runner := scriptedShell(t)
	for _, c := range []struct {
		password, message, phrase string
		headless                  bool
	}{
		{"sudo", "sudo: 3 incorrect password attempts", "sudo: 3 incorrect password attempts", false},
		{"attempt", "sudo: 1 incorrect password attempt", "sudo: 1 incorrect password attempt", false},
		{"authentication", "sudo: authentication failed", "sudo: authentication failed", false},
		{"Sorry", "[sudo] password for alice: Sorry, try again.", "[sudo] password for alice: Sorry, try again", false},
		{"password", "sudo: a password is required", "sudo: a password is required", true},
	} {
		profile := heldProfile(t, c.password)
		PublishSudo(profile, c.password)
		runner.output = "Reading lists\n" + c.message + "\n" + closingLines(s, "/work")
		result, err := s.Execute(context.Background(), "sudo true", Exec{Limit: 2000, Profile: profile})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(result.Output, c.password) {
			t.Fatalf("the password %q reads in %q", c.password, result.Output)
		}
		if !slices.Equal(result.Signals, []string{c.phrase}) {
			t.Fatalf("%q was seen as %q", c.message, result.Signals)
		}
		evidence := result.Output + "\n" + strings.Join(result.Signals, "\n")
		if c.headless && !SudoHeadless(evidence) || !c.headless && !SudoWrongPassword(evidence) {
			t.Fatalf("%q is not read from %q", c.message, evidence)
		}
	}
	profile := heldProfile(t, "hidden")
	PublishSudo(profile, "attempt")
	runner.output = strings.Repeat("a", 5000) + "\nsudo: 1 incorrect password attempt\n" + strings.Repeat("b", 5000) + closingLines(s, "/work")
	result, err := s.Execute(context.Background(), "sudo true", Exec{Limit: 2000, Profile: profile})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Signals) > 0 || SudoWrongPassword(result.Output+"\n"+strings.Join(result.Signals, "\n")) {
		t.Fatalf("a message in the omitted middle counts: %q", result.Signals)
	}
	// A log line that quotes an old rejection after other text, as sudo cat /var/log/auth.log prints one, is no message of sudo's own
	quoted := heldProfile(t, "quoted")
	PublishSudo(quoted, "attempt")
	runner.output = "Dec  1 10:00:00 host sudo[42]: sudo: 1 incorrect password attempt\n" + closingLines(s, "/work")
	result, err = s.Execute(context.Background(), "sudo true", Exec{Limit: 2000, Profile: quoted})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Signals) > 0 || SudoWrongPassword(result.Output+"\n"+strings.Join(result.Signals, "\n")) {
		t.Fatalf("a quoted message counts: %q", result.Signals)
	}
}

// A job's output is masked as it arrives, before the cap of what it keeps and the tails its polls and waits show cut it, so a password a
// background process prints again and again leaves no piece of itself in any of them, whatever pieces the output came in
func TestNoPieceOfAPasswordOutlivesAJobsCuts(t *testing.T) {
	profile := heldProfile(t, "job")
	password := "Hunter2-typed-sudo-pw"
	PublishSudo(profile, password)
	rng := rand.New(rand.NewPCG(13, 17))
	// Copies back to back at three paddings put a cut of the last 1,000 or 2,000 characters at least four bytes into one
	for _, pad := range []int{0, 7, 14} {
		j := newJob("proc_cuts", "cat leftover", profile)
		for _, piece := range splitAnywhere(rng, strings.Repeat(" ", pad)+strings.Repeat(password, 300), 60) {
			j.addIfRunning(piece)
		}
		j.mu.Lock()
		j.markExited(ptr(0), "exited", "")
		output := j.output
		j.mu.Unlock()
		for _, shown := range []string{output, strs.Tail(output, 1000), strs.Tail(output, 2000)} {
			if leaked := fourByteLeaks(shown, password); len(leaked) > 0 {
				t.Fatalf("pieces %q of the password survive padding %d", leaked, pad)
			}
		}
		if want := Exact(profile, strings.Repeat(" ", pad)+strings.Repeat(password, 300)); output != want {
			t.Fatalf("the job's output with padding %d is not the whole text masked", pad)
		}
	}
}

// The watch skips the rest of a line too long to search, searches the lines after it, and searches the last line at the end of the
// output though no line break ends it
func TestTheWatchSkipsALineTooLongToSearch(t *testing.T) {
	profile := heldProfile(t, "watch")
	c := newCollector(1<<20, "", profile, nil, sudoWatch)
	c.add(strings.Repeat("x", watchLineMax+1))
	c.add(" sudo: a terminal is required\nsudo: no tty present\nsudo: a password is required")
	c.render("", true)
	if want := []string{"sudo: a password is required", "sudo: no tty present"}; !slices.Equal(c.seen, want) {
		t.Fatalf("the watch saw %q, not %q", c.seen, want)
	}
}
