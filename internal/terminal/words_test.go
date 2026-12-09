package terminal

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A line bash runs, which a view may only hide where a heredoc provably holds it as data
const ran = "rm -rf /"

// The four heredoc views of a command, by name
func heredocViews(command string) map[string]string {
	return map[string]string{
		"StripInertHeredocs": StripInertHeredocs(command),
		"StripDataHeredocs":  StripDataHeredocs(command),
		"DropInertHeredocs":  DropInertHeredocs(command),
		"DropDataHeredocs":   DropDataHeredocs(command),
	}
}

// Quoted heredoc bodies that python, osascript or cat read are blanked in the keyword view, terminator lines too, their line breaks kept
func TestInertHeredocBodiesAreBlanked(t *testing.T) {
	for command, want := range map[string]string{
		"osascript <<'EOF'\nset out to \"count \" & (count of items)\nEOF": "osascript <<'EOF'\n\n",
		"python3 <<'EOF'\nz = a & b\nprint(z)\nEOF":                        "python3 <<'EOF'\n\n\n",
		"cat <<\"EOF\"\nfoo & bar\nEOF":                                    "cat <<\"EOF\"\n\n",
		"cat <<-'EOF'\n\tfoo & bar\n\tEOF":                                 "cat <<-'EOF'\n\n",
		"python3 - <<'END.X'\nmode = current & mask\nEND.X":                "python3 - <<'END.X'\n\n",
		"python3 - <<'A' 3<<'B'\none & two\nA\nthree & four\nB":            "python3 - <<'A' 3<<'B'\n\n\n\n",
		"FOO=1 env /usr/bin/python3.12 - <<'PY'\nx = a & b\nPY":            "FOO=1 env /usr/bin/python3.12 - <<'PY'\n\n",
		"cd /tmp && python3 - <<'PY'\nvalue = left & right\nPY":            "cd /tmp && python3 - <<'PY'\n\n",
		"echo 'ready to run'; python3 - <<'PY'\nvalue = left & right\nPY":  "echo 'ready to run'; python3 - <<'PY'\n\n",
		"printf ignored | python3 - <<'PY'\nvalue = left & right\nPY":      "printf ignored | python3 - <<'PY'\n\n",
		"python3 - <<'PY' 2>&1\nvalue = left & right\nPY":                  "python3 - <<'PY' 2>&1\n\n",
		"python3 - <<'PY' &>/tmp/python.log\nvalue = left & right\nPY":     "python3 - <<'PY' &>/tmp/python.log\n\n",
		"python3 - <<'PY'\nprint('ok')\nPY\nlong_running &":                "python3 - <<'PY'\n\n\nlong_running &",
		"python3 - <<'PY'\na & b\nc & d\nPY\necho done":                    "python3 - <<'PY'\n\n\n\necho done",
		"cat <<'A'\none & two\nA\ncat <<'B'\nthree & four\nB":              "cat <<'A'\n\n\ncat <<'B'\n\n",
		"cat <<-'PY'\npayload\n PY\nsleep 7 &\nPY\necho after":             "cat <<-'PY'\n\n\n\n\necho after",
		"python3 - <<'PY'\nz = a & b\nPY":                                  "python3 - <<'PY'\n\n",
		"cat <<\\EOF\nfoo & bar\nEOF":                                      "cat <<\\EOF\n\n",
		"cat <<E\"O\"F\nfoo & bar\nEOF":                                    "cat <<E\"O\"F\n\n",
		"cat <<\"a\\\"b\"\nfoo & bar\na\"b":                                "cat <<\"a\\\"b\"\n\n",
		"cat <<\"a\\xb\"\nfoo & bar\na\\xb":                                "cat <<\"a\\xb\"\n\n",
		"cat <<\"E$F\"\nfoo & bar\nE$F\nreboot":                            "cat <<\"E$F\"\n\n\nreboot",
		"cat <<\\$E\nfoo & bar\n$E\nreboot":                                "cat <<\\$E\n\n\nreboot",
		"cat <<''\nfoo & bar\n\nreboot":                                    "cat <<''\n\n\nreboot",
		"cat <<'EOF'\r\nfoo & bar\r\nEOF\r\nreboot":                        "cat <<'EOF'\r\n\n\nreboot",
		"cat <<'A'\nx & y\nA\n\n# note\ncat <<'B'\nz & w\nB":               "cat <<'A'\n\n\n\n# note\ncat <<'B'\n\n",
	} {
		got := StripInertHeredocs(command)
		if got != want {
			t.Errorf("%q strips to %q, want %q", command, got, want)
		}
		if strings.Count(got, "\n") != strings.Count(command, "\n") {
			t.Errorf("%q loses line breaks: %q", command, got)
		}
	}
}

// A heredoc that may run, an opener that can't be proven, and a << that opens nothing leave the command whole in every view
func TestHeredocsThatMayRunStayVisible(t *testing.T) {
	for _, command := range []string{
		"cat <<EOF\nfoo & bar\nEOF",
		"cat <<EOF\n$(nohup sleep 10 >/dev/null 2>&1 &)\nEOF",
		"bash <<'EOF'\nnohup sleep 10 >/dev/null 2>&1 &\nEOF",
		"python3 -c 'pass'; bash <<'EOF'\nnohup sleep 10 &\nEOF",
		"bash <<'EOF' | python3\nnohup sleep 10 &\nEOF",
		"cat <<'EOF' | sh\nnohup sleep 10 &\nEOF",
		"python3 -c $(bash <<'SH'\nnohup sleep 100 >/dev/null 2>&1 &\nprintf pass\nSH\n)",
		"python3() { bash; }; python3 <<'PY'\nnohup sleep 10 &\nPY",
		"python3 - <<'PY'; bash <<'SH'\nprint(1)\nPY\nbash x\nSH",
		": # <<EOF\nnohup sleep 10 &",
		"printf '<<EOF\nliteral'\nsleep 100 &",
		"cat <<<EOF\nnohup sleep 10 &",
		"python3 - <<'PY'\nsleep 100 &",
		"python3 - <<'PY' \\\n  >/dev/null &\nprint('ok')\nPY",
		"python3 server.py &",
		"sleep 100 & echo done",
		"python3 - <<'PY' &\nprint('ok')\nPY",
		"python3 - <<'PY' 2>&1 &\nprint('ok')\nPY",
		"cat <<\ntext & more",
		"cat <<",
		"cat <<'EOF'",
		"python3 - <<'PY'\npayload & text\n\tPY",
		"cat <<EOF | sh\n" + ran + "\nEOF",
		"cat <<'EOF' | sudo sh\nmkfs.ext4 /dev/sda\nEOF",
		"sh -s <<'EOF'\n" + ran + "\nEOF",
		"ssh host <<'EOF'\n" + ran + "\nEOF",
		"bash <<'EOF'\n" + ran + "\nEOF",
		"sudo bash <<'EOF'\n" + ran + "\nEOF",
		"docker exec -i c sh <<'EOF'\n" + ran + "\nEOF",
		"echo $((1<<2))\n" + ran,
		"x=$((a<<b))\n" + ran + "\nb",
		"cat <<$'E'\nx\nE\n" + ran + "\n$E",
		"cat <<$\"E\"\nx\nE\n" + ran + "\n$E",
		"cat <<'E'$'F'\nx\nEF\n" + ran + "\nE$F",
		"cat > notes.txt <<'EOF'\nNever run `rm -rf`.",
		"cat > notes.txt <<EOF\n$(" + ran + ")\nEOF",
		"cat > notes.txt <<'EOF'\n$(printf '%s' `" + ran + "`)",
		"cat <<'EOF' > \"$(pwd)/f\"\nx\nEOF\n" + ran,
		"echo `cat <<'EOF'`\nx\nEOF\n" + ran,
		"{ cat; } <<'EOF'\nx\nEOF",
		"cat <(true) <<'EOF'\nx\nEOF",
		"cat <<'A' <<B\na\nA\nb\nB",
		"cat <<'EOF' \\\n| sh\nx\nEOF",
		"cat <<'EOF' a#b | sh\nx\nEOF",
		"cat <<'EOF\nx\nEOF'",
		"& cat <<'EOF'\nx & y\nEOF",
		"cat <<'A'\nx & y\nA\ncat <<'B'",
		"cat <<'A'\nx & y\nA\necho $((1<<))",
		"cat <<'A'\nx & y\nA\ncat <<'B'\nnever ends",
	} {
		for view, got := range heredocViews(command) {
			if got != command {
				t.Errorf("%s turns %q into %q", view, command, got)
			}
		}
	}
}

// A python or osascript body is code that can reach a shell: the data views keep it, the inert views take it as data
func TestDataViewsKeepCodeBodies(t *testing.T) {
	for _, command := range []string{
		"python3 - <<'PY'\nos.system('x')\nPY",
		"osascript <<'EOF'\nos.system('x')\nEOF",
		"python3 - <<'EOF'\nimport os\nos.system('" + ran + "')\nEOF",
		"osascript <<'EOF'\ndo shell script \"" + ran + "\"\nEOF",
		"timeout 600 python3 - <<'PY' 2>&1 | grep -v x\nimport os\nos.system('systemctl --user restart app.service')\nPY",
		"python3 - <<'PY'\nimport os\nos.system(\"launchctl bootout gui/$(id -u)/app\")\nPY",
		"osascript <<'EOF'\ndo shell script \"launchctl bootout gui/501/app\"\nEOF",
	} {
		if got := StripDataHeredocs(command); got != command {
			t.Errorf("the data view blanks the code body of %q: %q", command, got)
		}
		if got := DropDataHeredocs(command); got != command {
			t.Errorf("the dropped data view takes out the code body of %q: %q", command, got)
		}
		opener, rest, _ := strings.Cut(command, "\n")
		terminator := rest[strings.LastIndexByte(rest, '\n')+1:]
		if got, want := StripInertHeredocs(command), opener+"\n"+strings.Repeat("\n", strings.Count(rest, "\n")); got != want {
			t.Errorf("the inert view of %q is %q, want %q", command, got, want)
		}
		if got, want := DropInertHeredocs(command), opener+"\n"+terminator; got != want {
			t.Errorf("the dropped inert view of %q is %q, want %q", command, got, want)
		}
	}
	if got := StripDataHeredocs("cat <<'EOF'\npayload text\nEOF"); got != "cat <<'EOF'\n\n" {
		t.Errorf("the data view keeps a cat body: %q", got)
	}
}

// A body taken out keeps its terminator line, so the opener never pairs with a later heredoc's terminator and every later line stays a
// command; a quote in a body or a comment opens nothing after it
func TestDroppedBodiesKeepTheirTerminators(t *testing.T) {
	for command, want := range map[string]string{
		"cat <<'EOF'\nx\nEOF\ntrue; \"reboot\"":                                    "cat <<'EOF'\nEOF\ntrue; \"reboot\"",
		"cat <<'EOF'\nx\nEOF\ntrue; \"reboot\"\nsed -n p <<'EOF'\nx\nEOF":          "cat <<'EOF'\nEOF\ntrue; \"reboot\"\nsed -n p <<'EOF'\nx\nEOF",
		"cat > a.md <<'EOF'\nx\nEOF\ntrue; \"reboot\"\ngrep x <<'EOF'\ny\nEOF":     "cat > a.md <<'EOF'\nEOF\ntrue; \"reboot\"\ngrep x <<'EOF'\ny\nEOF",
		"cat > notes.md <<'EOF'\nintro\n" + ran + "\nEOF\ngit add notes.md":        "cat > notes.md <<'EOF'\nEOF\ngit add notes.md",
		"cat <<'EOF'\n$'\\x72m'\nEOF\n$'\\x72m' -rf /":                             "cat <<'EOF'\nEOF\n$'\\x72m' -rf /",
		"cat > notes.txt <<'EOF'\nit's data\nEOF\n" + ran:                          "cat > notes.txt <<'EOF'\nEOF\n" + ran,
		"cat > notes.txt <<'EOF'\nsay \"hello\nEOF\ngit push --force":              "cat > notes.txt <<'EOF'\nEOF\ngit push --force",
		"cat > notes.txt <<'EOF' # don't expand\nit's data\nEOF\n" + ran:           "cat > notes.txt <<'EOF' # don't expand\nEOF\n" + ran,
		"# don't\ncat > notes.txt <<'EOF'\nit's data\nEOF\n" + ran:                 "# don't\ncat > notes.txt <<'EOF'\nEOF\n" + ran,
		"cat <<-'EOF'\n\tit's data\n\tEOF\n" + ran:                                 "cat <<-'EOF'\n\tEOF\n" + ran,
		"cat <<'A' > a\nit's data\nA\ncat <<'B' > b\nok\nB\n" + ran:                "cat <<'A' > a\nA\ncat <<'B' > b\nB\n" + ran,
		"cat > notes.txt <<'EOF'\n" + ran + "\nEOF\nwc -l notes.txt":               "cat > notes.txt <<'EOF'\nEOF\nwc -l notes.txt",
		"cat <<'EOF'\nit's\nEOF\ngrep -P 'x":                                       "cat <<'EOF'\nEOF\ngrep -P 'x",
		"cat <<'EOF' | grep x\nbody line\nEOF":                                     "cat <<'EOF' | grep x\nEOF",
		"cat <<'EOF'\nEOF\n" + ran:                                                 "cat <<'EOF'\nEOF\n" + ran,
		"cat > notes.txt <<'EOF'\n\tPY\nEOF\ncat > b <<'B'\nok\nB":                 "cat > notes.txt <<'EOF'\nEOF\ncat > b <<'B'\nB",
		"cat <<''\nit's data\n\n" + ran:                                            "cat <<''\n\n" + ran,
		"cat <<'EOF' > \"job.sh\"\n" + ran + "\nEOF\nbash job.sh":                  "cat <<'EOF' > \"job.sh\"\nEOF\nbash job.sh",
		"cat > notes.txt <<'EOF'\nit's data\nEOF\ncat > b <<'B'\nok\nB\necho done": "cat > notes.txt <<'EOF'\nEOF\ncat > b <<'B'\nB\necho done",
	} {
		if got := DropDataHeredocs(command); got != want {
			t.Errorf("%q drops to %q, want %q", command, got, want)
		}
		if got := DropInertHeredocs(command); got != want {
			t.Errorf("the inert view drops %q to %q, want %q", command, got, want)
		}
		if got := StripDataHeredocs(command); strings.Count(got, "\n") != strings.Count(command, "\n") || len(got) >= len(command) {
			t.Errorf("the data view blanks %q to %q", command, got)
		}
	}
}

// A $ in a delimiter is never read: bash ends a $'E' or $"E" body at E, not $E, so the command after it runs, and no view may hide it
func TestADollarInADelimiterIsNeverGuessed(t *testing.T) {
	for _, command := range []string{
		"cat <<$'E'\nx\nE\n" + ran + "\n$E",
		"cat <<$\"E\"\nx\nE\n" + ran + "\n$E",
		"cat <<'E'$'F'\nx\nEF\n" + ran + "\nE$F",
		"cat <<E$F\nx\nE$F\n" + ran,
		"cat <<-$'E'\n\tx\n\tE\n" + ran + "\n$E",
		"cat > notes.txt <<'A'\nx\nA\ncat <<$'E'\nx\nE\n" + ran + "\n$E",
	} {
		for view, got := range heredocViews(command) {
			if got != command {
				t.Errorf("%s hides the line after a $ delimiter of %q: %q", view, command, got)
			}
		}
		if spans, ok := HeredocBodies(command); ok {
			t.Errorf("the bodies of %q read as %v", command, spans)
		}
	}
	for unit, body := range HeredocWrites("cat <<$'E'\nx\nE\n" + ran + "\n$E") {
		t.Errorf("a $ delimiter's heredoc is written as %q, %q", unit, body)
	}
}

// Who reads a heredoc: assignments, a bare env, value-only wrappers and a directory may come before the owner's name, Unicode spaces
// and case folding read as Python reads them, and only pipes into text filters named bare may follow
func TestHeredocOwners(t *testing.T) {
	for opener, want := range map[string]struct{ inert, data bool }{
		"timeout 600 python3 - <<'PY'":                      {inert: true},
		"python3 - <<'PY' 2>&1 | grep -v x":                 {inert: true},
		"nice -n 5 python3 - <<'PY' | head -n 3":            {inert: true},
		"PYTHON3 - <<'PY'":                                  {inert: true},
		"python3.\u0661\u0662 - <<'PY'":                     {inert: true},
		"osascr\u0131pt <<'PY'":                             {inert: true},
		"o\u017fascript <<'PY'":                             {inert: true},
		"osascript <<'PY'":                                  {inert: true},
		"/usr/local/bin/python <<'PY'":                      {inert: true},
		"FOO=1 BAR=x/y env python3 <<'PY'":                  {inert: true},
		"cat <<'PY' | grep x":                               {inert: true, data: true},
		"cat <<'PY' | grep 'a|b'":                           {inert: true, data: true},
		"cat <<'PY' | head -n 3 | wc -l":                    {inert: true, data: true},
		"cat <<'PY' |& grep x":                              {inert: true, data: true},
		"cat <<'PY' 2>&1 | jq .":                            {inert: true, data: true},
		"cat <<'PY' |grep x":                                {inert: true, data: true},
		"true && cat <<'PY'":                                {inert: true, data: true},
		"true || cat <<'PY'":                                {inert: true, data: true},
		"CAT <<'PY'":                                        {inert: true, data: true},
		"cat\u00a0<<'PY'":                                   {inert: true, data: true},
		"\u0130X=1 cat <<'PY'":                              {inert: true, data: true},
		"\u212AEY=1 cat <<'PY'":                             {inert: true, data: true},
		"T\u0130MEOUT 5 cat <<'PY'":                         {inert: true, data: true},
		"timeout -s KILL 10 cat <<'PY'":                     {inert: true, data: true},
		"timeout --signal=TERM 5s cat <<'PY'":               {inert: true, data: true},
		"timeout -k 5 1.5m cat <<'PY'":                      {inert: true, data: true},
		"/usr/bin/timeout --preserve-status 600 cat <<'PY'": {inert: true, data: true},
		"nice cat <<'PY'":                                   {inert: true, data: true},
		"nice -n -5 cat <<'PY'":                             {inert: true, data: true},
		"nice -10 cat <<'PY'":                               {inert: true, data: true},
		"nohup nice -n 5 cat <<'PY'":                        {inert: true, data: true},
		"stdbuf -oL -eL cat <<'PY'":                         {inert: true, data: true},
		"ionice -c 3 -n 7 cat <<'PY'":                       {inert: true, data: true},
		"LC_ALL=C env timeout 5 /bin/cat <<'PY'":            {inert: true, data: true},
		"cat <<'PY' # | sh":                                 {inert: true, data: true},
		"cat <<'PY'\u00a0# | sh":                            {inert: true, data: true},
		"cat <<'PY'\x1c> out":                               {inert: true, data: true},
		"cat <<'PY'\u2003> out":                             {inert: true, data: true},
		"cat <<'PY' > \"out.txt\"":                          {inert: true, data: true},
		"cat > out.txt <<'PY'":                              {inert: true, data: true},
		"timeout 5 bash <<'PY'":                             {},
		"python3 - <<'PY' | bash":                           {},
		"python3 - <<'PY' | grep x | sh":                    {},
		"env -S 'bash -s' python3 <<'PY'":                   {},
		"cat <<'PY' | sort --compress-program=sh":           {},
		"cat <<'PY' > run.sh; f=run.sh; bash \"$f\"":        {},
		"cat <<'PY' | cat > run.sh && bash run.sh":          {},
		"cat <<'PY' | ./grep":                               {},
		"cat <<'PY' | tee run.sh":                           {},
		"cat <<'PY' | xargs sh":                             {},
		"cat <<'PY' | less":                                 {},
		"cat <<'PY' | GREP x":                               {},
		"cat <<'PY' || true":                                {},
		"cat <<'PY' && true":                                {},
		"cat <<'PY' & wait":                                 {},
		"cat <<'PY' a#b | sh":                               {},
		"cat <<'PY'\u2003| sh":                              {},
		"& cat <<'PY'":                                      {},
		"timeout cat <<'PY'":                                {},
		"env FOO=1 cat <<'PY'":                              {},
		"sudo cat <<'PY'":                                   {},
		"nice -n cat <<'PY'":                                {},
		"xargs cat <<'PY'":                                  {},
		"catalog <<'PY'":                                    {},
		"cat <<PY":                                          {},
	} {
		command := opener + "\nbody & text\nPY\necho after"
		blanked := opener + "\n\n\necho after"
		for _, view := range []struct {
			name   string
			masked bool
			got    string
		}{
			{"StripInertHeredocs", want.inert, StripInertHeredocs(command)},
			{"StripDataHeredocs", want.data, StripDataHeredocs(command)},
		} {
			switch {
			case view.masked && view.got != blanked:
				t.Errorf("%s keeps the body of %q: %q", view.name, opener, view.got)
			case !view.masked && view.got != command:
				t.Errorf("%s hides the body of %q: %q", view.name, opener, view.got)
			}
		}
	}
}

// Every heredoc body, quoted or not, by byte offsets without its terminator line, an unquoted body's backslash line ends joined as bash
// joins them; none when a << can't be read or a body never ends
func TestHeredocBodies(t *testing.T) {
	for command, want := range map[string][]string{
		"echo hi":    nil,
		"cat <<<EOF": nil,
		"cat <<'EOF' > scratch/n.md\nit's data\nEOF\nrm '-rf' scratch": {"it's data\n"},
		"cat <<EOF\nx\\\nEOF\nkill -9 '-1'\nEOF":                       {"x\\\nEOF\nkill -9 '-1'\n"},
		"cat <<'EOF'\nx\\\nEOF\nkill -9 '-1'":                          {"x\\\n"},
		"cat <<\"kill -9 '-1'\"\nnotes\nkill -9 '-1'":                  {"notes\n"},
		"echo \"$(cat <<'EOF'\nkill -9 '-1'\nEOF\n)\"":                 nil,
		"echo \"$((1 << 2))\"; kill -9 '-1'":                           nil,
		"cat <<EOF\nx\nE\\\nOF\nrest":                                  {"x\nE\\\n"},
		"cat <<-EOF\n\tx\n\tEOF\n":                                     {"\tx\n"},
		"cat <<'A' <<B\na\nA\nb\nB\necho mid\ncat <<'C'\nc\nC\n":       {"a\n", "b\n", "c\n"},
		"echo \u00e9; cat <<'E'\nb\u00f8dy\nE":                         {"b\u00f8dy\n"},
		"cat <<'E'\nE":                                                 {""},
		"cat <<''":                                                     {""},
		"cat <<'' <<''":                                                {"", ""},
		"x=$((a<<b))\n" + ran + "\nb":                                  {ran + "\n"},
		"cat <<EOF\n\\\\\nEOF\n":                                       {"\\\\\n"},
		"cat <<EOF\n\\\n\\\nEOF\n":                                     {"\\\n\\\n"},
		"cat <<EOF\na\\\n\\\nEOF\nx\nEOF":                              {"a\\\n\\\nEOF\nx\n"},
		"cat <<EOF\nx\\\\\\\n\\\\\nEOF\n":                              {"x\\\\\\\n\\\\\n"},
		"cat <<'EOF'\r\nbody\r\nEOF\r\n":                               {"body\r\n"},
	} {
		spans, ok := HeredocBodies(command)
		if !ok {
			t.Errorf("the bodies of %q are not read", command)
			continue
		}
		var bodies []string
		for _, span := range spans {
			bodies = append(bodies, command[span[0]:span[1]])
		}
		if !slices.Equal(bodies, want) {
			t.Errorf("the bodies of %q are %q, want %q", command, bodies, want)
		}
	}
	command := "echo \u00e9; cat <<'E'\nb\u00f8dy\nE"
	start := strings.Index(command, "b\u00f8dy")
	if spans, _ := HeredocBodies(command); !slices.Equal(spans, [][2]int{{start, start + len("b\u00f8dy\n")}}) {
		t.Errorf("the body of %q is at %v, want byte offsets from %d", command, spans, start)
	}
	if spans, ok := HeredocBodies("cat <<'' <<''"); !ok || !slices.Equal(spans, [][2]int{{13, 13}, {13, 13}}) {
		t.Errorf("bodies opened on the last line are at %v, %v, want the end of the text", spans, ok)
	}
	for _, command := range []string{
		"echo $((1 << 2)); kill -9 '-1'",
		"echo $((1<<2))\n" + ran,
		"cat <<'EOF'\nbody",
		"cat <<EOF",
		"cat <<'EOF",
		"cat <<\nx",
		"cat <<$'E'\nx\nE\n",
		"cat > f <<EOF\nx\\\nEOF\n",
		"cat <<EOF\n\\\\\\\nEOF\n",
		"cat <<EOF\nx\\\\\\\n\\\nEOF\n",
		"cat <<'A'\nx\nA\necho $((1<<))",
		"cat <<'A'\nx\nA\ncat <<'B'\nnever ends",
	} {
		if spans, ok := HeredocBodies(command); ok {
			t.Errorf("the bodies of %q read as %v", command, spans)
		}
	}
}

// Each command line that opens heredocs, from the simple command owning its first heredoc, with its bodies as written, up to the first
// opener that can't be read or body that never ends
func TestHeredocWrites(t *testing.T) {
	type write struct{ unit, body string }
	for command, want := range map[string][]write{
		"echo hi": nil,
		"cat > /tmp/gw.sh <<'EOF'\n#!/usr/bin/env bash\nsleep 300\nEOF\nchmod +x /tmp/gw.sh\nbash /tmp/gw.sh": {
			{"cat > /tmp/gw.sh <<'EOF'", "#!/usr/bin/env bash\nsleep 300\n"}},
		"cat <<'EOF' | tee /tmp/gw.sh >/dev/null\nsleep 300\nEOF\nbash /tmp/gw.sh": {
			{"cat <<'EOF' | tee /tmp/gw.sh >/dev/null", "sleep 300\n"}},
		"cd /tmp && cat > gw.sh <<'EOF'\nx\nEOF":         {{" cat > gw.sh <<'EOF'", "x\n"}},
		"cat > /tmp/x <<EOF\n$HOME\nEOF":                 {{"cat > /tmp/x <<EOF", "$HOME\n"}},
		"cat <<'A' > a; cat <<'B' > b\none\nA\ntwo\nB\n": {{"cat <<'A' > a; cat <<'B' > b", "one\ntwo\n"}},
		"cat > gw.sh <<'EOF'\ncat <<'DOC'\nEOF\ncat > gw.sh <<'EOF'\nsystemctl restart app\nDOC\nEOF\nbash gw.sh": {
			{"cat > gw.sh <<'EOF'", "cat <<'DOC'\n"}, {"cat > gw.sh <<'EOF'", "systemctl restart app\nDOC\n"}},
		"cat >> gw.sh <<'EOF'\nsystemctl \\\nEOF\ncat >> gw.sh <<'EOF'\nrestart app\nEOF\nbash gw.sh": {
			{"cat >> gw.sh <<'EOF'", "systemctl \\\n"}, {"cat >> gw.sh <<'EOF'", "restart app\n"}},
		"cat > a <<'A'\nx\nA\ncat <<$'E'\ny\nE\ncat > b <<'B'\nz\nB": {{"cat > a <<'A'", "x\n"}},
		"cat > a <<'A'\nx\nA\ncat > b <<'B'\nnever":                  {{"cat > a <<'A'", "x\n"}},
		"cat > f <<EOF\nx\\\nEOF\n":                                  {{"cat > f <<EOF", "x\\\n"}},
		"cat <<''":                                                   {{"cat <<''", ""}},
		"& cat <<'EOF'\nx\nEOF":                                      {{"& cat <<'EOF'", "x\n"}},
		"cat <<-'EOF'\n\tx\n\tEOF\necho after":                       {{"cat <<-'EOF'", "\tx\n"}},
		"echo \"<<'EOF'\"\ncat > a <<'A'\nx\nA":                      {{"cat > a <<'A'", "x\n"}},
		"cat <<'EOF'\nx":                                             nil,
		"cat > /tmp/gw.sh<<'EOF'\nx\nEOF\nbash /tmp/gw.sh":           {{"cat > /tmp/gw.sh<<'EOF'", "x\n"}},
		"cat >/tmp/gw.sh<<'EOF'\nx\nEOF\nbash /tmp/gw.sh":            {{"cat >/tmp/gw.sh<<'EOF'", "x\n"}},
		"cat <<'EOF'>/tmp/gw.sh\nx\nEOF\nbash /tmp/gw.sh":            {{"cat <<'EOF'>/tmp/gw.sh", "x\n"}},
		"cat <<'EOF' &>/tmp/gw.sh\nx\nEOF\nbash /tmp/gw.sh":          {{"cat <<'EOF' &>/tmp/gw.sh", "x\n"}},
		"cat >1.sh <<'EOF'\nx\nEOF\nbash 1.sh":                       {{"cat >1.sh <<'EOF'", "x\n"}},
		"cat > a <<'EOF'\nx\nEOF\nnohup bash a &\ncat > a <<'EOF'\ny\nEOF": {
			{"cat > a <<'EOF'", "x\n"}, {"cat > a <<'EOF'", "y\n"}},
	} {
		var got []write
		for unit, body := range HeredocWrites(command) {
			got = append(got, write{unit, body})
		}
		if !slices.Equal(got, want) {
			t.Errorf("the writes of %q are %q, want %q", command, got, want)
		}
	}
	read := 0
	for range HeredocWrites("cat > a <<'A'\nx\nA\ncat > b <<'B'\ny\nB") {
		read++
		break
	}
	if read != 1 {
		t.Errorf("a reader that stops at the first write read %d", read)
	}
}

// Long and malformed inputs come out right: a 300-line write is taken out whole, 200 unterminated openers and 20,000 joined backslash
// lines keep every view whole, and 2,000 written files each keep their terminator
func TestLongHeredocInputs(t *testing.T) {
	command := "cat > notes.md <<'EOF'\n" + strings.Repeat("line: it's a plain sentence with words\n", 300) + "EOF"
	if got := DropDataHeredocs(command); got != "cat > notes.md <<'EOF'\nEOF" {
		t.Errorf("a long write drops to %q", got)
	}
	for _, command := range []string{strings.Repeat("cat <<EOF\n", 200), "cat <<EOF\n" + strings.Repeat("\\\\\\\n", 20000) + "EOF\n"} {
		for view, got := range heredocViews(command) {
			if got != command {
				t.Errorf("%s changes a malformed command of %d bytes", view, len(command))
			}
		}
		if _, ok := HeredocBodies(command); ok {
			t.Errorf("the bodies of a malformed command of %d bytes are read", len(command))
		}
	}
	if got, want := DropDataHeredocs(strings.Repeat("cat > f <<'E'\nx & y\nE\n", 2000)), strings.Repeat("cat > f <<'E'\nE\n", 2000); got != want {
		t.Errorf("2,000 writes drop to %d bytes, want %d", len(got), len(want))
	}
}

// Python's whitespace is one rule: strs.Space, the class strs.SpaceClass and the set str.isspace accepts agree on every character
func TestPythonWhitespaceIsOneRule(t *testing.T) {
	class := regexp.MustCompile(`^[` + strs.SpaceClass + `]$`)
	isspace := func(r rune) bool {
		switch {
		case r >= 0x09 && r <= 0x0d, r >= 0x1c && r <= 0x20, r == 0x85, r == 0xa0, r == 0x1680, r >= 0x2000 && r <= 0x200a, r == 0x2028,
			r == 0x2029, r == 0x202f, r == 0x205f, r == 0x3000:
			return true
		}
		return false
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		want := isspace(r)
		if strs.Space(r) != want {
			t.Errorf("strs.Space(%U) is %v", r, !want)
		}
		if class.MatchString(string(r)) != want {
			t.Errorf("strs.SpaceClass matches %U: %v", r, !want)
		}
	}
}
