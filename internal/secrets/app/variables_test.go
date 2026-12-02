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
		t.Fatalf("the table sent is %v", got)
	}
	// A name no variable can have and one the store fills already are refused, the name it has now taken
	for typed, ok := range map[string]bool{"OPENAI_API_KEY": true, "API_KEY": true, "OTHER": false, "1BAD": false, "two words": false} {
		if said := checkRename(source, "API_KEY", typed); (said == "") != ok {
			t.Fatalf("the name %q is judged %q", typed, said)
		}
	}
}

func TestReferenceFieldTakesWrittenReferences(t *testing.T) {
	source := &secretsv1.Source{Label: "1Password", Scheme: "op", Example: "op://Private/OpenAI/credential"}
	field := referenceField(source, "op://${OP_VAULT}/OpenAI/credential")
	// The reference in use is offered as it is written
	if field.Value != "op://${OP_VAULT}/OpenAI/credential" {
		t.Fatalf("the field holds %q", field.Value)
	}
	for typed, ok := range map[string]bool{
		"op://Private/OpenAI/credential": true,
		"${OP_REFERENCE}":                true,
		"Private/OpenAI/credential":      false,
	} {
		if got := field.Check(typed); (got == "") != ok {
			t.Fatalf("the reference %q is judged %q", typed, got)
		}
	}
}
