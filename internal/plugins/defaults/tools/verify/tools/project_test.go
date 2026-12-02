package tools

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The tool is sent required arguments of none as an empty list and its phases as every step a run takes, so no provider refuses a request
// it is offered in, and the schema it declares is what the model is sent, as it needs nothing fitted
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
		t.Errorf("the tool's required arguments are sent as %s", got)
	}
	steps, err := json.Marshal(Steps)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(sent.Parameters.Properties.Phases.Items.Enum); got != string(steps) || len(Steps) != len(recipes.Phases)+1 {
		t.Errorf("the phases are offered as %s", got)
	}
	definitions := tools.Definitions([]tools.Def{def}, &tools.Env{})
	function, _ := definitions[0]["function"].(map[string]any)
	if reflect.ValueOf(function["parameters"]).Pointer() != reflect.ValueOf(def.Schema["parameters"]).Pointer() {
		t.Error("the tool's schema needed fitting before it could be sent")
	}
}
