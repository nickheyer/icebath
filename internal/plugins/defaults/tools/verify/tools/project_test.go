package tools

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Verify that project() emits a non-null required array, lists all steps in phases.enum, and passes schema normalization unchanged.
func TestProjectSchemaHoldsNoNull(t *testing.T) {
	def := (&registrant{}).project()
	raw, err := json.Marshal(def.Schema)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Parameters struct {
			Required   json.RawMessage `json:"required"`
			Properties struct {
				Phases struct {
					Items struct {
						Enum json.RawMessage `json:"enum"`
					} `json:"items"`
				} `json:"phases"`
			} `json:"properties"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if got := string(sent.Parameters.Required); got != "[]" {
		t.Errorf("parameters.required = %s, want []", got)
	}
	steps, err := json.Marshal(Steps)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(sent.Parameters.Properties.Phases.Items.Enum); got != string(steps) || len(Steps) != len(recipes.Phases)+1 {
		t.Errorf("phases.items.enum = %s, want %s", got, steps)
	}
	definitions := tools.Definitions([]tools.Def{def}, &tools.Env{})
	function, _ := definitions[0]["function"].(map[string]any)
	if reflect.ValueOf(function["parameters"]).Pointer() != reflect.ValueOf(def.Schema["parameters"]).Pointer() {
		t.Error("schema parameters were modified during tool definition conversion")
	}
}
