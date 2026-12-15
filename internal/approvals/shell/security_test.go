package shell

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
)

// Verify runas wrapper parsing across Windows switches, quoted command lines, and info-only switches (T434).
func TestRunasWrapper(t *testing.T) {
	runs := Runs("runas", []string{"/user:admin", "cmd /c shutdown /s /t 0"})
	if !slices.ContainsFunc(runs, func(r Run) bool { return r.Shell && r.Code == "cmd /c shutdown /s /t 0" }) {
		t.Errorf("Runs(runas, single cmd string) = %+v, want Shell run for cmd /c shutdown /s /t 0", runs)
	}

	runs = Runs("runas", []string{"/noprofile", "/env", "/user:DOMAIN\\bob", `"C:\Program Files\tool.exe" --flag "arg 1"`})
	if len(runs) != 1 || !runs[0].Shell || !strings.Contains(runs[0].Code, `C:\Program Files\tool.exe`) || !strings.Contains(runs[0].Code, "arg 1") {
		t.Errorf("Runs(runas, quoted Windows path) = %+v", runs)
	}

	args := []string{"/netonly", "/savecred", "/trustlevel:0x20000", "/machine", "powershell", "-c", "whoami"}
	runs = Runs("runas", args)
	if len(runs) != 1 || runs[0].Shell || !slices.Equal(runs[0].Argv(args), []string{"powershell", "-c", "whoami"}) {
		t.Errorf("Runs(runas, multi-arg) = %+v", runs)
	}

	for _, info := range [][]string{{"/showtrustlevels"}, {"/?"}, {"/help"}} {
		if runs := Runs("runas", info); len(runs) != 0 {
			t.Errorf("Runs(runas, %q) = %+v, want none", info, runs)
		}
	}
}

// Verify echoOutput refuses ambiguous backslash escapes without -e, refuses trailing text after \c with -e, and handles -e/-E order.
func TestEchoOutputEscapesAndXpgEcho(t *testing.T) {
	unknownCases := []string{
		`echo 'hi\c; mkfs.ext4 /dev/sda1' | sh`,
		`echo -E 'hi\c' | sh`,
		`echo -e -E 'a\nb' | sh`,
		`echo -e 'hi\c; mkfs.ext4 /dev/sda1' | sh`,
	}
	for _, line := range unknownCases {
		start := strings.LastIndex(line, "| ") + 2
		if in := New(line).Input(line, start); in.Known {
			t.Errorf("Input(%q) returned Known=true (%q), want Known=false", line, in.Text)
		}
	}

	knownCases := []struct {
		line string
		want string
	}{
		{`echo -e 'a\nb' | sh`, "a\nb\n"},
		{`echo -E -e 'a\nb' | sh`, "a\nb\n"},
		{`echo -e 'hi\c' | sh`, "hi"},
		{`echo -e '\u0072\u006d' | sh`, "rm\n"},
	}
	for _, c := range knownCases {
		start := strings.LastIndex(c.line, "| ") + 2
		in := New(c.line).Input(c.line, start)
		if !in.Known || in.Text != c.want {
			t.Errorf("Input(%q) = (%q, known=%v), want (%q, true)", c.line, in.Text, in.Known, c.want)
		}
	}
}

// Verify stdin decoders fail closed when given file operands, -in, or BSD -i so decoy stdin cannot hide file payloads.
func TestDecoderFileOperandsFailClosed(t *testing.T) {
	decoy := base64.StdEncoding.EncodeToString([]byte("echo hi\n"))
	failClosed := []string{
		"echo " + decoy + " | base64 -d /tmp/evil.b64 | sh",
		"echo " + decoy + " | base64 -d -i/tmp/evil.b64 | sh",
		"echo " + decoy + " | base64 -d --input=/tmp/evil.b64 | sh",
		"echo " + decoy + " | basenc --base64 -d /tmp/evil.b64 | sh",
		"echo 6869 | xxd -r -p /tmp/evil.hex | sh",
		"echo " + decoy + " | openssl base64 -d -in /tmp/evil.b64 | sh",
		"echo hi | cat -- /tmp/evil | sh",
	}
	for _, line := range failClosed {
		start := strings.LastIndex(line, "| ") + 2
		if in := New(line).Input(line, start); in.Known {
			t.Errorf("Input(%q) returned Known=true (%q), want Known=false", line, in.Text)
		}
	}

	okCases := []struct {
		line string
		want string
	}{
		{"echo " + decoy + " | base64 -d | sh", "echo hi\n"},
		{"echo " + decoy + " | base64 -d - | sh", "echo hi\n"},
		{"echo 68690a | xxd -rp | sh", "hi\n"},
		{"echo 68690a | xxd -pr | sh", "hi\n"},
	}
	for _, c := range okCases {
		start := strings.LastIndex(c.line, "| ") + 2
		in := New(c.line).Input(c.line, start)
		if !in.Known || in.Text != c.want {
			t.Errorf("Input(%q) = (%q, known=%v), want (%q, true)", c.line, in.Text, in.Known, c.want)
		}
	}
}

// Verify \uHHHH and \UHHHHHHHH escapes in printf and %b, plus \c stopping %b output.
func TestPrintfUnicodeEscapes(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{`printf '\u006d\u006b\u0066\u0073' | sh`, "mkfs"},
		{`printf '\U00000072\U0000006d' | sh`, "rm"},
		{`printf '%b' '\u0072\u006d' | sh`, "rm"},
		{`printf '%b' 'a\cb' | sh`, "a"},
	}
	for _, c := range cases {
		start := strings.LastIndex(c.line, "| ") + 2
		in := New(c.line).Input(c.line, start)
		if !in.Known || in.Text != c.want {
			t.Errorf("Input(%q) = (%q, known=%v), want (%q, true)", c.line, in.Text, in.Known, c.want)
		}
	}
}

// Verify pipe depth tracking enforces maxProducers cleanly.
func TestPipeDepthBoundEnforcesMaxProducers(t *testing.T) {
	shallow := "echo hi" + strings.Repeat(" | cat", 4) + " | sh"
	start := strings.LastIndex(shallow, "| ") + 2
	if in := New(shallow).Input(shallow, start); !in.Known || in.Text != "hi\n" {
		t.Errorf("shallow pipe Input = (%q, known=%v), want (\"hi\\n\", true)", in.Text, in.Known)
	}

	deep := "echo hi" + strings.Repeat(" | cat", maxProducers+4) + " | sh"
	start = strings.LastIndex(deep, "| ") + 2
	if in := New(deep).Input(deep, start); in.Known {
		t.Errorf("deep pipe exceeding maxProducers returned Known=true (%q), want Known=false", in.Text)
	}
}

// Verify sed and awk only honor --sandbox when it appears as a genuine option before -- and before positional operands.
func TestSedAndAwkSandboxFlagPosition(t *testing.T) {
	mustExtract := []struct {
		name string
		args []string
		want string
	}{
		{"sed", []string{"e mkfs.ext4 /dev/sda1", "--", "--sandbox"}, "mkfs.ext4 /dev/sda1"},
		{"sed", []string{"e mkfs.ext4 /dev/sda1", "--sandbox"}, "mkfs.ext4 /dev/sda1"},
		{"sed", []string{"-e", "--sandbox", "-e", "e mkfs.ext4 /dev/sda1"}, "mkfs.ext4 /dev/sda1"},
		{"awk", []string{`BEGIN{system("mkfs.ext4 /dev/sda1")}`, "--", "--sandbox"}, "mkfs.ext4 /dev/sda1"},
		{"awk", []string{"-v", "x=--sandbox", `BEGIN{system("mkfs.ext4 /dev/sda1")}`}, "mkfs.ext4 /dev/sda1"},
		{"awk", []string{`BEGIN{system("mkfs.ext4 /dev/sda1")}`, "--sandbox"}, "mkfs.ext4 /dev/sda1"},
	}
	for _, c := range mustExtract {
		runs := Runs(c.name, c.args)
		if !slices.ContainsFunc(runs, func(r Run) bool { return r.Shell && r.Code == c.want }) {
			t.Errorf("Runs(%s, %q) = %+v, want Shell run %q", c.name, c.args, runs, c.want)
		}
	}

	for _, c := range []struct {
		name string
		args []string
	}{
		{"sed", []string{"--sandbox", "e mkfs.ext4 /dev/sda1"}},
		{"awk", []string{"--sandbox", `BEGIN{system("mkfs.ext4 /dev/sda1")}`}},
	} {
		if runs := Runs(c.name, c.args); len(runs) != 0 {
			t.Errorf("Runs(%s, %q) with leading --sandbox = %+v, want none", c.name, c.args, runs)
		}
	}
}

// Verify sed regex bracket expressions ([...], [^/], [:alpha:], []...]) do not prematurely terminate delimited patterns.
func TestSedBracketExpressionsInDelimited(t *testing.T) {
	cases := []struct {
		script  string
		want    string
		unknown bool
	}{
		{`s/[^/]/x/; e mkfs.ext4 /dev/sda1`, "mkfs.ext4 /dev/sda1", false},
		{`/[^/]/e mkfs.ext4 /dev/sda1`, "mkfs.ext4 /dev/sda1", false},
		{`s/[]/]/x/; e mkfs.ext4 /dev/sda1`, "mkfs.ext4 /dev/sda1", false},
		{`s/[[:alpha:]/]/x/; e mkfs.ext4 /dev/sda1`, "mkfs.ext4 /dev/sda1", false},
		{`s/[[:alpha:]/]/x/e`, "", true},
	}
	for _, c := range cases {
		cmds, unknown, _ := sedCommands(c.script)
		if c.want != "" && !slices.Contains(cmds, c.want) {
			t.Errorf("sedCommands(%q) = (%q, %q), want command %q", c.script, cmds, unknown, c.want)
		}
		if c.unknown && unknown == "" {
			t.Errorf("sedCommands(%q) returned empty unknown, want non-empty", c.script)
		}
	}
}

// Verify codeArguments flags dynamic tails/expressions after literal prefixes and awkCommands handles concatenated string operands.
func TestCodeArgumentsAndAwkConcatenatedExpressions(t *testing.T) {
	dynamicCode := []struct {
		family, code string
	}{
		{"python", `os.system("echo " + evil)`},
		{"python", `os.system("echo %s" % evil)`},
		{"python", `os.system("echo {}".format(evil))`},
		{"python", `subprocess.run(["sh", "-c", evil])`},
		{"python", `subprocess.run(["sh", "-c"] + [evil])`},
		{"node", `spawnSync("sh", ["-c", evil])`},
		{"node", `child_process.spawnSync("sh", ["-c", evil])`},
		{"node", `child_process.execFileSync("sh", ["-c", evil])`},
		{"node", `child_process.execFile("sh", ["-c", evil])`},
		{"node", `child_process.execSync("echo " + evil)`},
		{"node", `cp.spawnSync("sh", ["-c", evil])`},
		{"bun", `Bun.spawnSync(["sh", "-c", evil])`},
		{"node", `execSync("echo " + evil)`},
		{"perl", `system("sh", "-c", $evil)`},
	}
	for _, c := range dynamicCode {
		if _, unknown := CodeCommands(c.family, c.code); unknown == "" {
			t.Errorf("CodeCommands(%s, %q) returned empty unknown, want non-empty", c.family, c.code)
		}
	}
	if _, unknown := CodeCommands("python", `subprocess.run(["echo", "hi"], shell=False)`); unknown != "" {
		t.Errorf("CodeCommands(benign kwarg) returned unknown %q, want empty", unknown)
	}
	if cmds, unknown := CodeCommands("node", `spawnSync("echo", ["hi"], {stdio: "inherit"})`); unknown != "" || !slices.Contains(cmds, "echo hi") {
		t.Errorf("CodeCommands(benign spawnSync) = (%q, %q), want \"echo hi\" with no unknown", cmds, unknown)
	}

	cmds, unknown, _ := awkCommands(`BEGIN { print | "rm" " -rf /" }`)
	if unknown != "" || !slices.Contains(cmds, "rm -rf /") {
		t.Errorf("awkCommands(pipe concat) = (%q, %q), want [\"rm -rf /\"]", cmds, unknown)
	}
	if _, unknown, _ := awkCommands(`BEGIN { print | "echo " evil }`); unknown == "" {
		t.Errorf("awkCommands(pipe dynamic tail) returned empty unknown, want non-empty")
	}
	cmds, unknown, _ = awkCommands(`BEGIN { ("rm" " -rf /") | getline }`)
	if unknown != "" || !slices.Contains(cmds, "rm -rf /") {
		t.Errorf("awkCommands(getline concat) = (%q, %q), want [\"rm -rf /\"]", cmds, unknown)
	}
	if _, unknown, _ := awkCommands(`BEGIN { ("echo " evil) | getline }`); unknown == "" {
		t.Errorf("awkCommands(getline dynamic tail) returned empty unknown, want non-empty")
	}
}

// Verify substituteVariables includes the all-last variable assignment combination across multiple reassigned variables.
func TestSubstituteVariablesIncludesAllLastCombination(t *testing.T) {
	cmd := "A=echo; B=hi; A=mkfs.ext4; B=/dev/sda1; $A $B"
	forms := New(cmd).Resolved(cmd)
	if !slices.ContainsFunc(forms, func(f string) bool { return strings.Contains(f, "mkfs.ext4 /dev/sda1") }) {
		t.Errorf("Resolved(%q) = %q, want a form containing \"mkfs.ext4 /dev/sda1\"", cmd, forms)
	}
}

// Verify partial and concatenated literal command substitutions resolve and unexpanded command words report Expands() == true.
func TestPartialAndConcatenatedCommandSubstitutions(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{`m$(printf kfs.ext4) /dev/sda1`, "mkfs.ext4 /dev/sda1"},
		{`$(printf mkfs)$(printf .ext4) /dev/sda1`, "mkfs.ext4 /dev/sda1"},
		{`"$(printf mkfs.ext4)" /dev/sda1`, `"mkfs.ext4" /dev/sda1`},
	}
	for _, c := range cases {
		forms := New(c.cmd).Resolved(c.cmd)
		if !slices.Contains(forms, c.want) {
			t.Errorf("Resolved(%q) = %q, want %q", c.cmd, forms, c.want)
			continue
		}
		words, ok := New(c.want).Words(c.want, 0)
		if !ok || !slices.Equal(WordValues(words), []string{"mkfs.ext4", "/dev/sda1"}) {
			t.Errorf("Words(%q) = (%q, %v), want [mkfs.ext4 /dev/sda1]", c.want, WordValues(words), ok)
		}
	}
	if !New("m$(unknown)").Expands("m$(unknown)", nil) {
		t.Error("Expands(\"m$(unknown)\") = false, want true")
	}
}

// Verify sequenceOf handles math.MinInt64 bounds without signed overflow or panic.
func TestSequenceOfMinInt64DoesNotPanic(t *testing.T) {
	for _, word := range []string{
		"{-9223372036854775808..-9223372036854775807}",
		"{-9223372036854775808..9223372036854775807..-9223372036854775808}",
		"{9223372036854775807..-9223372036854775808}",
	} {
		_, _ = New(word).BraceWords(word)
	}
}

// Verify carried array assignments containing command substitutions keep them in Statements while marking the array variable opaque.
func TestCarriedArrayAssignmentWithCommandSubstitution(t *testing.T) {
	c := ReadCarried("declare -ax A=($(mkfs.ext4 /dev/sda1))\n")
	if c == nil || !c.Opaque["A"] || !strings.Contains(c.Statements, "mkfs.ext4 /dev/sda1") {
		t.Errorf("ReadCarried(array with subst) = %+v, want Opaque[A]=true and Statements containing mkfs.ext4 /dev/sda1", c)
	}
	plain := ReadCarried("declare -a A=(one two)\n")
	if plain == nil || !plain.Opaque["A"] || plain.Statements != "" {
		t.Errorf("ReadCarried(plain array) = %+v, want Opaque[A]=true and empty Statements", plain)
	}
}

// Verify containerMounts parses Unix, Windows drive-letter, and --mount bind specifications and skips named volumes (X400 + Windows fix).
func TestContainerMountsWindowsAndUnix(t *testing.T) {
	r := reading{opts: []opt{
		{name: "-v", value: "/a:/b:ro,z", has: true},
		{name: "-v", value: "cache:/data", has: true},
		{name: "--mount", value: "type=volume,src=v,dst=/d", has: true},
		{name: "--mount", value: "type=bind,source=./x,target=/y,ro=true", has: true},
		{name: "-v", value: "~/x:/y", has: true},
		{name: "-v", value: `C:\Users\alice\skills:/s`, has: true},
		{name: "-v", value: `C:\Users\alice\skills:/ro:ro`, has: true},
		{name: "-v", value: `C:\src:C:\dst:ro`, has: true},
		{name: "--mount", value: `type=bind,src=C:\Users\alice\skills,dst=/win`, has: true},
	}}
	want := []Mount{
		{From: "/a", To: "/b", ReadOnly: true},
		{From: "~/x", To: "/y", ReadOnly: false},
		{From: `C:\Users\alice\skills`, To: "/s", ReadOnly: false},
		{From: `C:\Users\alice\skills`, To: "/ro", ReadOnly: true},
		{From: `C:\src`, To: `C:\dst`, ReadOnly: true},
		{From: "./x", To: "/y", ReadOnly: true},
		{From: `C:\Users\alice\skills`, To: "/win", ReadOnly: false},
	}
	got := containerMounts(r)
	if !slices.Equal(got, want) {
		t.Errorf("containerMounts = %+v, want %+v", got, want)
	}

	runs := Runs("docker", []string{"run", "-v", "/a:/b", "img"})
	if len(runs) != 1 || !runs[0].Remote || runs[0].Shell || !slices.Equal(runs[0].Mounts, []Mount{{From: "/a", To: "/b"}}) {
		t.Errorf("Runs(docker run -v /a:/b img) = %+v, want one remote mount-carrying run", runs)
	}
}
