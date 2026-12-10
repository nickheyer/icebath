package gguf

import (
	"slices"
	"testing"
)

// Test chat templates exercising different reasoning and tool-calling patterns.
const (
	switched = `{% for m in messages %}{{ m.role }}:{{ m.content }}{% if m.reasoning_content %}[{{ m.reasoning_content }}]{% endif %}
{% endfor %}{% if tools %}{% for t in tools %}{{ t.function.name }}{% endfor %}{% endif %}{% if add_generation_prompt %}assistant:` +
		`{% if enable_thinking is defined and not enable_thinking %}[quiet]{% endif %}{% endif %}`
	effortful = `{% for m in messages %}{{ m.content }}{% endfor %}{% if reasoning_effort in ['low', 'high'] %}effort={{ reasoning_effort }}` +
		`{% endif %}`
	plainTemplate = `{% for m in messages %}{{ m.content }}{% endfor %}`
)

func TestProbeFindsASwitchToolsAndReasoning(t *testing.T) {
	a := Probe(switched)
	if !a.Known || !a.Tools || !a.Toggle || !a.Thinks || len(a.Efforts) != 0 {
		t.Fatalf("unexpected switched Probe() = %+v", a)
	}
}

func TestProbeKeepsTheEffortsThatChangeTheText(t *testing.T) {
	a := Probe(effortful)
	if !a.Known || a.Tools || a.Toggle || !a.Thinks || !slices.Equal(a.Efforts, []string{"low", "high"}) {
		t.Fatalf("unexpected effort Probe() = %+v", a)
	}
}

func TestProbeOfAPlainTemplate(t *testing.T) {
	if a := Probe(plainTemplate); !a.Known || a.Tools || a.Thinks || a.Toggle || len(a.Efforts) != 0 {
		t.Fatalf("unexpected plain Probe() = %+v", a)
	}
	if a := Probe("{% for %}"); a.Known {
		t.Fatal("invalid template probed as Known")
	}
	if a := Probe(""); a.Known {
		t.Fatal("empty template probed as Known")
	}
}
