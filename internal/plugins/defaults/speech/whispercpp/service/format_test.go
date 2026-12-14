package service

import (
	"errors"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

func TestFormatPreservesPathsAcrossQuotedAndUnquotedTemplates(t *testing.T) {
	values := map[string]string{
		"input_path": "/tmp/my recordings/clip's \"1\".wav",
		"output_dir": "/tmp/out dir",
		"language":   "en",
		"model":      "model-a",
	}
	for _, tpl := range []string{
		`whisper-cli -f {input_path} -of {output_dir}/transcript -l {language} -m {model}`,
		`whisper-cli -f "{input_path}" -of "{output_dir}/transcript" -l "{language}" -m "{model}"`,
		`whisper-cli -f '{input_path}' -of '{output_dir}/transcript' -l '{language}' -m '{model}'`,
	} {
		line, err := format(tpl, values)
		if err != nil {
			t.Fatalf("format(%q) failed: %v", tpl, err)
		}
		argv, err := strs.Shell(line)
		if err != nil {
			t.Fatalf("strs.Shell(%q) failed: %v", line, err)
		}
		want := []string{
			"whisper-cli",
			"-f", values["input_path"],
			"-of", values["output_dir"] + "/transcript",
			"-l", values["language"],
			"-m", values["model"],
		}
		if !slices.Equal(argv, want) {
			t.Fatalf("template %q parsed to %q, want %q", tpl, argv, want)
		}
	}

	if _, err := format("whisper-cli {unknown}", values); err == nil {
		t.Fatal("expected missingError for unknown placeholder")
	} else if missing, ok := errors.AsType[*missingError](err); !ok || missing.name != "unknown" {
		t.Fatalf("unexpected error %T: %v", err, err)
	}
}
