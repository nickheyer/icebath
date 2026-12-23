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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// heldProfile creates an isolated profile name cleaned up at test exit.
func heldProfile(t *testing.T, name string) string {
	profile := "held-" + t.Name() + "-" + name
	t.Cleanup(func() { redact.Forget(profile) })
	return profile
}

// splitAnywhere splits text at up to cuts random byte offsets.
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

// abText builds an a/b string of roughly n bytes to exercise overlapping patterns.
func abText(rng *rand.Rand, n int) string {
	var b strings.Builder
	for b.Len() < n {
		b.WriteString([]string{"a", "b", "ab", "abab"}[rng.IntN(4)])
	}
	return b.String()
}

// fourByteLeaks returns any 4-byte substrings of value appearing in text.
func fourByteLeaks(text, value string) []string {
	var out []string
	for i := 0; i+4 <= len(value); i++ {
		if strings.Contains(text, value[i:i+4]) {
			out = append(out, value[i:i+4])
		}
	}
	return out
}

// heldHost creates a Terminal backed by a temporary config directory.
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

// scriptedRunner emits fixed output (including shell wrapper markers) for every command.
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

// endedProc is a Proc that exits once its output pipe is written.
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

// scriptedShell creates a Shell backed by a scriptedRunner.
func scriptedShell(t *testing.T) (*Shell, *scriptedRunner) {
	runner := &scriptedRunner{}
	return NewShell(&Spec{Terminal: heldHost(t)}, runner, ShellOptions{Backend: "scripted", Timeout: 30 * time.Second}), runner
}

// closingLines formats the wrapper's pipeline status and ending cwd markers.
func closingLines(s *Shell, dir string) string {
	return "\n" + s.pipeMarker + "0" + s.pipeMarker + "\n\n" + s.cwdMarker + dir + s.cwdMarker + "\n"
}

// quietEnv is a no-op Environment for job kill tests.
type quietEnv struct{ Environment }

func (quietEnv) Execute(context.Context, string, Exec) (*Result, error) { return &Result{}, nil }

// Verify arbitrarily split output matches single-pass Exact masking in both jobs and collectors,
// including prefix-overlapping secrets and trailing buffers.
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
			t.Fatalf("job output for %q split as %q = %q, want %q", text, pieces, j.output, want)
		}
		if got := c.render("", true); got != want {
			t.Fatalf("collector output for %q split as %q = %q, want %q", text, pieces, got, want)
		}
	}
}

// Verify self-overlapping and mutually overlapping secrets match Exact masking across arbitrary splits.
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
			t.Fatalf("scrubber output for %q split as %q = %q, want %q", text, pieces, out.String(), want)
		}
	}
}

// Verify repeated self-overlapping values bound the buffered tail to under twice the longest secret.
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
		t.Fatalf("buffered tail reached %d bytes", most)
	}
	j.mu.Lock()
	j.markExited(ptr(0), "exited", "")
	j.mu.Unlock()
	if want := Exact(profile, strings.Repeat("1234", 100)); j.output != want {
		t.Fatalf("repeated job output = %q, want %q", j.output, want)
	}
}

// Verify prefixEnd matches a brute-force longest proper prefix check even beyond probeMisses.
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
				t.Fatalf("prefixEnd(%q, %q, %d) = %d, want %d", text, value, least, got, want)
			}
		}
	}
}

// Verify non-final snapshots omit the buffered tail, expose it via held(), and mask it once completed.
func TestASnapshotLeavesTheHeldEndOut(t *testing.T) {
	profile := heldProfile(t, "snapshot")
	PublishSudo(profile, "hunter2")
	c := newCollector(1000, "", profile, []string{"__MARK__"}, nil)
	c.add("stage hun")
	if got := c.render("", false); got != "stage " {
		t.Fatalf("snapshot = %q, want %q", got, "stage ")
	}
	if held := c.held(); held != "hun" {
		t.Fatalf("held buffer = %q, want %q", held, "hun")
	}
	c.add("ter2 done\n")
	if got, want := c.render("", true), "stage "+redact.SourceMark+" done\n"; got != want {
		t.Fatalf("final output = %q, want %q", got, want)
	}
}

// Verify killing a job flushes and masks any buffered tail in its kill receipt.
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
		t.Fatalf("scrubber buffer = %q, want %q", held, "hun")
	}
	report := tm.Jobs.Kill(context.Background(), nil, "", j.ID, "", false)
	if report.Status != "killed" || report.Output == nil || *report.Output != "stage hun" {
		t.Fatalf("kill report = %+v", report)
	}
}

// Verify Truncate masks secrets before truncating so fragments do not survive, while leaving text under the cap untouched.
func TestTruncateMasksHeldValuesBeforeItCuts(t *testing.T) {
	profile := heldProfile(t, "truncate")
	password := "Hunter2-typed-sudo-pw"
	PublishSudo(profile, password)
	// Test three paddings so head/tail cuts land at least 4 bytes inside a repeated secret.
	for _, pad := range []int{0, 7, 14} {
		got := Truncate(profile, strings.Repeat(" ", pad)+strings.Repeat(password, 300), 2000, "")
		if !strings.Contains(got, "TRUNCATED") {
			t.Fatalf("output was not truncated: %q", got)
		}
		if leaked := fourByteLeaks(got, password); len(leaked) > 0 {
			t.Fatalf("password fragments %q survived padding %d", leaked, pad)
		}
	}
	long := strings.Repeat("k", 100)
	redact.Fill(profile, long)
	if got, want := Truncate(profile, "key="+long, 50, ""), Exact(profile, "key="+long); got != want || strings.Contains(got, "TRUNCATED") {
		t.Fatalf("post-mask fitting text = %q, want %q", got, want)
	}
	under := "under the cap " + password
	if got := Truncate(profile, under, 2000, ""); got != under {
		t.Fatalf("text under cap = %q, want %q", got, under)
	}
}

// Verify sudo passwords stay scoped to their profile, survive empty source updates, and stay masked even when short.
func TestThePipedSudoPasswordIsHeldForItsProfile(t *testing.T) {
	profile, other := heldProfile(t, "piped"), heldProfile(t, "other")
	PublishSudo(profile, "Configured-env-sudo-pw")
	redact.Publish(profile, redact.SourcesOrigin, map[string]string{}, redact.Least)
	if got := Exact(profile, "leftover: Configured-env-sudo-pw"); strings.Contains(got, "Configured-env-sudo-pw") {
		t.Fatalf("password leaked after source refresh: %q", got)
	}
	if got := Exact(other, "Configured-env-sudo-pw"); got != "Configured-env-sudo-pw" {
		t.Fatalf("unrelated profile masked password: %q", got)
	}
	PublishSudo(profile, "Configured-env-sudo-px")
	if got := Exact(profile, "Configured-env-sudo-pw Configured-env-sudo-px"); got != redact.SourceMark+" "+redact.SourceMark {
		t.Fatalf("multiple passwords = %q", got)
	}
	for _, typed := range []string{"hunter2", "t00r!"} {
		short := heldProfile(t, typed)
		PublishSudo(short, typed)
		redact.Publish(short, redact.SourcesOrigin, map[string]string{"API_TOKEN": "abc1234"}, redact.Least)
		if got, want := Exact(short, typed+"\nabc1234"), redact.SourceMark+"\nabc1234"; got != want {
			t.Fatalf("typed %q = %q, want %q", typed, got, want)
		}
	}
}

// Verify collector truncation leaves no fragments of repeated passwords.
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
			t.Fatalf("output was not truncated: %q", result.Output)
		}
		if leaked := fourByteLeaks(result.Output, password); len(leaked) > 0 {
			t.Fatalf("password fragments %q survived padding %d: %q", leaked, pad, result.Output)
		}
		if result.Cwd != "/work" || !slices.Equal(result.Pipeline, []int{0}) {
			t.Fatalf("cwd=%q pipeline=%v, want /work [0]", result.Cwd, result.Pipeline)
		}
	}
}

// Verify ending cwd containing a secret is extracted cleanly before masking without leaking markers, while user-printed markers stay in output.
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
			t.Fatalf("result.Cwd = %q, want %q", result.Cwd, c.dir)
		}
		if strings.Contains(result.Output, "__ICEBATH_") || strings.Contains(result.Output, "sudo") {
			t.Fatalf("unexpected marker or secret in output: %q", result.Output)
		}
		if !slices.Equal(result.Pipeline, []int{0}) {
			t.Fatalf("pipeline = %v, want [0]", result.Pipeline)
		}
	}
	// Command-printed markers (split across lines or trailing) remain normal output alongside real closing markers.
	printed := "a\n" + s.cwdMarker + " hidden\nline2 " + s.cwdMarker + "\nb\n" + s.cwdMarker + "/home/te"
	runner.output = printed + closingLines(s, project)
	result, err := s.Execute(context.Background(), "printf", Exec{Limit: 1000, Profile: profile})
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != printed || result.Cwd != project {
		t.Fatalf("output=%q cwd=%q, want %q %q", result.Output, result.Cwd, printed, project)
	}
}

// Verify sudo diagnostics are matched in raw visible output even when masked, while matches in truncated middles or quoted logs are ignored.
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
			t.Fatalf("password %q leaked in %q", c.password, result.Output)
		}
		if !slices.Equal(result.Signals, []string{c.phrase}) {
			t.Fatalf("%q matched as %q", c.message, result.Signals)
		}
		evidence := result.Output + "\n" + strings.Join(result.Signals, "\n")
		if c.headless && !SudoHeadless(evidence) || !c.headless && !SudoWrongPassword(evidence) {
			t.Fatalf("%q not detected from %q", c.message, evidence)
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
		t.Fatalf("omitted middle match counted: %q", result.Signals)
	}
	// Quoted rejection lines (such as from auth.log) are not treated as live sudo diagnostics.
	quoted := heldProfile(t, "quoted")
	PublishSudo(quoted, "attempt")
	runner.output = "Dec  1 10:00:00 host sudo[42]: sudo: 1 incorrect password attempt\n" + closingLines(s, "/work")
	result, err = s.Execute(context.Background(), "sudo true", Exec{Limit: 2000, Profile: quoted})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Signals) > 0 || SudoWrongPassword(result.Output+"\n"+strings.Join(result.Signals, "\n")) {
		t.Fatalf("quoted match counted: %q", result.Signals)
	}
}

// Verify job output is masked incrementally before truncation so repeated passwords leave no fragments across tails.
func TestNoPieceOfAPasswordOutlivesAJobsCuts(t *testing.T) {
	profile := heldProfile(t, "job")
	password := "Hunter2-typed-sudo-pw"
	PublishSudo(profile, password)
	rng := rand.New(rand.NewPCG(13, 17))
	// Test three paddings so 1000- and 2000-char tails cut inside a repeated password.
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
				t.Fatalf("password fragments %q survived padding %d", leaked, pad)
			}
		}
		if want := Exact(profile, strings.Repeat(" ", pad)+strings.Repeat(password, 300)); output != want {
			t.Fatalf("job output with padding %d does not match Exact", pad)
		}
	}
}

// Verify rawWatch skips overly long lines, inspects subsequent lines, and scans an unterminated final line.
func TestTheWatchSkipsALineTooLongToSearch(t *testing.T) {
	profile := heldProfile(t, "watch")
	c := newCollector(1<<20, "", profile, nil, sudoWatch())
	c.add(strings.Repeat("x", watchLineMax+1))
	c.add(" sudo: a terminal is required\nsudo: no tty present\nsudo: a password is required")
	c.render("", true)
	if want := []string{"sudo: a password is required", "sudo: no tty present"}; !slices.Equal(c.seen, want) {
		t.Fatalf("watch matched %q, want %q", c.seen, want)
	}
}

// TestDrainStopLeavesOutputForTheNextReader verifies stopping one drain leaves the output pipe usable for a subsequent
// drain so later writes are captured once each without loss.
func TestDrainStopLeavesOutputForTheNextReader(t *testing.T) {
	r, w, err := OutputPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	p := &endedProc{out: r, done: make(chan struct{})}
	out := newCollector(0, "", "", nil, nil)

	d := draining(p, out)
	if _, err := w.Write([]byte("one")); err != nil {
		close(p.done)
		w.Close()
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for out.count() < len("one") {
		if time.Now().After(deadline) {
			d.stop()
			close(p.done)
			w.Close()
			t.Fatal("first drain did not ingest initial output")
		}
		time.Sleep(5 * time.Millisecond)
	}

	d.stop()
	d.join(5 * time.Second)
	select {
	case <-d.done:
	default:
		close(p.done)
		w.Close()
		t.Fatal("first drain did not finish after stop")
	}

	if _, err := w.Write([]byte("two")); err != nil {
		close(p.done)
		w.Close()
		t.Fatal(err)
	}
	d2 := draining(p, out)
	close(p.done)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	d2.join(5 * time.Second)
	select {
	case <-d2.done:
	default:
		t.Fatal("second drain did not finish after process exit and pipe close")
	}
	if got := out.render("", true); got != "onetwo" {
		t.Fatalf("collector output = %q, want %q", got, "onetwo")
	}
}
