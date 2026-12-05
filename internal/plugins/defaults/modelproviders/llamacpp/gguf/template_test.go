package gguf

import (
	"slices"
	"testing"
)

// Templates written for the test, each with one way of taking what a request hands it.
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
		t.Fatalf("the switched template probes as %+v", a)
	}
}

func TestProbeKeepsTheEffortsThatChangeTheText(t *testing.T) {
	a := Probe(effortful)
	if !a.Known || a.Tools || a.Toggle || !a.Thinks || !slices.Equal(a.Efforts, []string{"low", "high"}) {
		t.Fatalf("the effort template probes as %+v", a)
	}
}

func TestProbeOfAPlainTemplate(t *testing.T) {
	if a := Probe(plainTemplate); !a.Known || a.Tools || a.Thinks || a.Toggle || len(a.Efforts) != 0 {
		t.Fatalf("the plain template probes as %+v", a)
	}
	if a := Probe("{% for %}"); a.Known {
		t.Fatal("a template that does not parse probes as known")
	}
	if a := Probe(""); a.Known {
		t.Fatal("a missing template probes as known")
	}
}
