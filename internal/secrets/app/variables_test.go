package app

import (
	"reflect"
	"testing"

	"go.yaml.in/yaml/v3"

	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
)

func TestRenameSendsTheTableAsWritten(t *testing.T) {
	source := &secretsv1.Source{Label: "1Password", Scheme: "op", Bindings: []*secretsv1.Binding{
		{Variable: "API_KEY", Reference: "op://${OP_VAULT}/OpenAI/credential"}, {Variable: "OTHER", Reference: "op://Private/Other/credential"}}}
	text, err := renamedTable(source.GetBindings(), "API_KEY", "OPENAI_API_KEY")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := yaml.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"OPENAI_API_KEY": "op://${OP_VAULT}/OpenAI/credential", "OTHER": "op://Private/Other/credential"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got table %v, want %v", got, want)
	}
	// checkRename rejects invalid names and duplicates while allowing the variable's current name.
	for typed, ok := range map[string]bool{"OPENAI_API_KEY": true, "API_KEY": true, "OTHER": false, "1BAD": false, "two words": false} {
		if said := checkRename(source, "API_KEY", typed); (said == "") != ok {
			t.Fatalf("checkRename(%q) = %q, want ok=%v", typed, said, ok)
		}
	}
}

func TestReferenceFieldTakesWrittenReferences(t *testing.T) {
	source := &secretsv1.Source{Label: "1Password", Scheme: "op", Example: "op://Private/OpenAI/credential"}
	field := referenceField(source, "op://${OP_VAULT}/OpenAI/credential")
	// Preserve the unexpanded reference string in the field value.
	if field.Value != "op://${OP_VAULT}/OpenAI/credential" {
		t.Fatalf("got field value %q", field.Value)
	}
	for typed, ok := range map[string]bool{
		"op://Private/OpenAI/credential": true,
		"${OP_REFERENCE}":                true,
		"Private/OpenAI/credential":      false,
	} {
		if got := field.Check(typed); (got == "") != ok {
			t.Fatalf("field.Check(%q) = %q, want ok=%v", typed, got, ok)
		}
	}
}
