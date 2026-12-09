package redact

import (
	"strings"
	"testing"
)

// The text as each surface that masks command line flags gives it back: a forced pass, a forced file read, the output of a command that
// is no file read, and egress
func flagSurfaces(text, command string) []string {
	return []string{
		Shapes(text, Mode{Force: true}),
		Shapes(text, Mode{Force: true, Read: true}),
		Command("", text, command, Mode{Force: true}, nil),
		Egress("", text, false, false),
	}
}

// A dash before a credential word in source or prose is no flag: a single dash right after a closer is code, and a flag of a list that
// is followed by the next flag, a key of a mapping or a word is no secret
func TestFlagsDashWordsOfCodeAreNoFlags(t *testing.T) {
	for _, text := range []string{
		`X}-token context.", +`,
		`print("a)-token bcd")`,
		`{"msg": "done)-token abc"}`,
		`const re = /^x within the (\\d+)-token context/u;`,
		"template `${n}-token budget`",
		`arg("--token", "Service-account token to store in .env")`,
		`("python", ["--token", "-c", "print(1)"])`,
		`@click.option("--token", "token")`,
		`SENSITIVE_FLAGS = ["--password", "passwd", "--token", "secret"]`,
		`_FLAG_FOR = {"api": "--api-key", "base_url": "--base-url", "reasoning": "--reasoning"}`,
	} {
		for i, out := range flagSurfaces(text, "cat src.ts") {
			if out != text {
				t.Errorf("surface %d changed %q to %q", i, text, out)
			}
		}
	}
}

// A secret given as a flag is masked on every surface wherever the flag stands: after a separator, a gutter, a closer when it has two
// dashes, a comma, a slash, and as quoted items of an argument list, the flag itself kept
func TestFlagsCommandLineSecretsMasked(t *testing.T) {
	for _, c := range [][2]string{
		{"--token abc123", "abc123"},
		{"docker run --token abc123", "abc123"},
		{`tool --password "S3cretPassw0rd!x"`, "S3cretPassw0rd!x"},
		{`" -token abc123"`, "abc123"},
		{"EXTRA_ARGS=--password=hunter2Secret9", "hunter2Secret9"},
		{"args=(--password hunter2Secret9)", "hunter2Secret9"},
		{"2|--password hunter2Secret9", "hunter2Secret9"},
		{"run.sh:3:--password hunter2Secret9", "hunter2Secret9"},
		{`tool \--password hunter2Secret9`, "hunter2Secret9"},
		{"tool\n--api-key abc123def456", "abc123def456"},
		{"gcloud x --args=a,--password hunter2Secret9", "hunter2Secret9"},
		{"run(a)--token=hunter2Secret9", "hunter2Secret9"},
		{"args=a,-token hunter2Secret9", "hunter2Secret9"},
		{"x;-password=hunter2Secret9", "hunter2Secret9"},
		{"./bin/-token hunter2Secret9", "hunter2Secret9"},
		{"subprocess.run(['cmd','-token','hunter2Secret9'])", "hunter2Secret9"},
		{`["--password", "hunter2Secret9"]`, "hunter2Secret9"},
		{`["docker", "login", "-u", "me", "-p", "hunter2Secret9"]`, "hunter2Secret9"},
	} {
		for i, out := range flagSurfaces(c[0], "ps aux") {
			if strings.Contains(out, c[1]) {
				t.Errorf("surface %d left %q in %q", i, c[1], out)
			}
			if !strings.Contains(out, "-token") && !strings.Contains(out, "-password") && !strings.Contains(out, "--api-key") &&
				!strings.Contains(out, `"-p"`) {
				t.Errorf("surface %d lost the flag of %q: %q", i, c[0], out)
			}
		}
	}
}
