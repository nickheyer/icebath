package models

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/models"
	geminicliconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func TestModelsAreSentUnderTheIdsCodeAssistServes(t *testing.T) {
	for id, want := range map[string]string{"gemini-3.5-flash": "gemini-3-flash", "models/gemini-2.5-pro": "gemini-2.5-pro",
		"gemini-3.1-pro-preview": "gemini-3.1-pro-preview"} {
		if got := Wire(id); got != want {
			t.Errorf("%s is sent as %s, not %s", id, got, want)
		}
	}
}

func TestEachModelThinksAsGeminiCLISays(t *testing.T) {
	pro := Facts("gemini-3.1-pro-preview", 1)
	if pro.Window != 1_048_576 || pro.MaxOutput != 65_536 || pro.Reasoning.Default != "high" || len(pro.Reasoning.Efforts) != 2 ||
		pro.Vendor != "google" {
		t.Errorf("Gemini 3.1 Pro is %+v", pro)
	}
	if old := Facts("gemini-2.5-pro", 2); !old.Reasoning.Budget || len(old.Reasoning.Efforts) != 0 {
		t.Errorf("Gemini 2.5 Pro thinks as %+v", old.Reasoning)
	}
	if unknown := Facts("gemini-9-ultra", 3); unknown.Title != "gemini-9-ultra" || unknown.Reasoning.Known {
		t.Errorf("an unknown model is %+v", unknown)
	}
}

func TestAnAccountWhoseQuotaCantBeReadListsGeminiCLIsModels(t *testing.T) {
	rows, ok := lister{}.List(context.Background(), &models.Env{Route: provider.Route{Spec: geminicliconfig.Name}})
	if !ok || len(rows) != len(offered) || rows[0].ID != offered[0].id || !rows[0].Default || rows[1].Default || rows[0].Rank != 1 {
		t.Errorf("the list is %+v", rows)
	}
	if _, ok := (lister{}).List(context.Background(), &models.Env{Route: provider.Route{Spec: "gemini"}}); ok {
		t.Error("another kind's models were listed")
	}
}
