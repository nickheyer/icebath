package approvals

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
)

func TestWritesFiles(t *testing.T) {
	writing := []string{
		`open(p, "w")`,
		`tarfile.open(p, "w:gz")`,
		`File.new(p, "a+")`,
		`ZipFile(p, 'w')`,
		`open p, "w"`,
		`open(F, ">$p")`,
		`open(p, mode="w")`,
		`os.open(p, os.O_WRONLY)`,
		`z.writestr("a", "b")`,
		`fs.writeFileSync(p, s)`,
		`file_put_contents($p, $s)`,
		`Deno.writeTextFile(p, s)`,
		`File.binwrite(p, s)`,
		`os.unlink(p)`,
		`fs.rm(p, cb)`,
		`File.delete(p)`,
		`FileUtils.rm_rf p`,
		`p.unlink()`,
		`os.replace(a, b)`,
		`p.replace("/tmp/x")`,
		`fs.rmSync(p)`,
		`hardlink(a, b)`,
		`mklink a b`,
		`CreateHardLink(a, b)`,
		`Set-Content $p x`,
		`Out-File $p`,
		`Remove-Item $p`,
		`Export-Csv $p`,
		`iwr $u -OutFile $p`,
		`ri $p`,
		`[IO.Directory]::Delete($p)`,
		`System.IO.StreamWriter`,
		`f.WriteAllText(p, s)`,
		`echo x > f`,
		`sed -i s/a/b/ f`,
		`rmdir $d`,
		`["rm", p]`,
		`subprocess.run(["rm", "-rf", p])`,
		`system("x")`,
		`exec ls`,
		`qx{x}`,
		`%x(x)`,
	}
	for _, sample := range writing {
		if !writesFiles(sample) {
			t.Errorf("writesFiles(%q) = false, want true", sample)
		}
	}

	reading := []string{
		`print(open('/x/SKILL.md').read())`,
		`open('a.md')`,
		`open('/x/words.txt')`,
		`puts File.read("/x/SKILL.md")`,
		`console.log(require("fs").readFileSync("/x/a", "utf8"))`,
		`json.dumps(x)`,
	}
	for _, sample := range reading {
		if writesFiles(sample) {
			t.Errorf("writesFiles(%q) = true, want false", sample)
		}
	}
}

func TestAttachedEnd(t *testing.T) {
	cases := []struct {
		family, arg string
		j, want     int
	}{
		{"perl", "-i.bake", 1, 7},
		{"perl", "-CSDe", 1, 4},
		{"perl", "-0777pe", 1, 5},
		{"perl", "-0x1Fe", 1, 6},
		{"perl", "-d:Trace", 1, 8},
		{"perl", "-dte", 1, 3},
		{"perl", "-ne", 1, 2},
		{"ruby", "-Ke", 1, 3},
		{"ruby", "-W:no-deprecated", 1, 16},
		{"ruby", "-W0e", 1, 2},
		{"ruby", "-Fe", 1, 3},
		{"python", "-Bc", 1, 2},
	}
	for _, c := range cases {
		if got := shell.AttachedEnd(c.family, c.arg, c.j); got != c.want {
			t.Errorf("AttachedEnd(%q, %q, %d) = %d, want %d", c.family, c.arg, c.j, got, c.want)
		}
	}
}

func TestReadProgram(t *testing.T) {
	eq := func(got, want programRun) bool {
		return slices.Equal(got.code, want.code) &&
			slices.Equal(got.dirs, want.dirs) &&
			got.file == want.file &&
			got.stdin == want.stdin &&
			slices.Equal(got.handed, want.handed)
	}

	cases := []struct {
		family string
		args   []string
		want   programRun
	}{
		{"python", []string{"-c", "code", "a", "b"}, programRun{code: []string{"code"}, handed: []string{"a", "b"}}},
		{"python", []string{"-ccode"}, programRun{code: []string{"code"}}},
		{"python", []string{"x.py", "-c", "y"}, programRun{file: "x.py", handed: []string{"-c", "y"}}},
		{"python", []string{"-m", "mod", "x"}, programRun{}},
		{"python", nil, programRun{stdin: true}},
		{"python", []string{"-", "a"}, programRun{stdin: true, handed: []string{"a"}}},
		{"perl", []string{"-ne", "code", "x"}, programRun{code: []string{"code"}, handed: []string{"x"}}},
		{"perl", []string{"-e", "a", "-e", "b"}, programRun{code: []string{"a", "b"}}},
		{"perl", []string{"-i.e", "s.pl", "f"}, programRun{file: "s.pl", handed: []string{"f"}}},
		{"ruby", []string{"-C", "d", "-e", "c"}, programRun{dirs: []string{"d"}, code: []string{"c"}}},
		{"ruby", []string{"-r", "lib", "s.rb"}, programRun{file: "s.rb"}},
		{"node", []string{"-r", "./p.js", "s.js", "a"}, programRun{file: "s.js", handed: []string{"a"}}},
		{"php", []string{"-f", "s.php", "a"}, programRun{file: "s.php", handed: []string{"a"}}},
		{"php", []string{"-B", "b", "-F", "s.php"}, programRun{code: []string{"b"}, file: "s.php"}},
		{"deno", []string{"eval", "--ext", "ts", "code"}, programRun{code: []string{"code"}}},
		{"deno", []string{"run", "-A", "main.ts", "a"}, programRun{file: "main.ts", handed: []string{"a"}}},
		{"bun", []string{"run", "build"}, programRun{}},
		{"bun", []string{"--cwd", "d", "x.ts"}, programRun{dirs: []string{"d"}, file: "x.ts"}},
	}
	for _, c := range cases {
		if got := readProgram(c.family, c.args); !eq(got, c.want) {
			t.Errorf("readProgram(%q, %q) = %+v, want %+v", c.family, c.args, got, c.want)
		}
	}

	// node -pe code includes code in run.code.
	if got := readProgram("node", []string{"-pe", "code"}); !slices.Contains(got.code, "code") {
		t.Errorf("readProgram(node, [-pe code]).code = %q, want it to contain \"code\"", got.code)
	}

	// End-of-options (--) treats the next word as the script file across every family.
	for _, family := range []string{"python", "node", "perl", "ruby", "php", "deno", "bun", "lua"} {
		want := programRun{file: "s.x", handed: []string{"a"}}
		if got := readProgram(family, []string{"--", "s.x", "a"}); !eq(got, want) {
			t.Errorf("readProgram(%q, [-- s.x a]) = %+v, want %+v", family, got, want)
		}
	}
}
