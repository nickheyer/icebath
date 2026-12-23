package provider

import (
	"testing"

	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
)

// meters builds synthetic meter rows in Azure Retail Prices API naming styles.
func meters() []MeterRow {
	items := []any{}
	add := func(product, sku string, price float64, unit string) {
		items = append(items, map[string]any{"productName": product, "skuName": sku, "meterName": sku + " Tokens", "retailPrice": price,
			"unitOfMeasure": unit, "type": "Consumption", "armRegionName": "regiona"})
	}
	add("Azure Acme Line9", "9.1 alpha inp Gl", 2, "1M")
	add("Azure Acme Line9", "9.1 alpha opt Gl", 10, "1M")
	add("Azure Acme Line9", "9.1 alpha cd inp Gl", 0.2, "1M")
	add("Azure Acme Line9", "9.1 alpha CdWr12h Gl", 5, "1M")
	add("Azure Acme Line9", "9.1 alpha Cd Wr Gl", 2.5, "1M")
	add("Azure Acme Line9", "9.1 alpha pp inp Gl", 4, "1M")
	add("Azure Acme Line9", "9.1 alpha pp opt Gl", 20, "1M")
	add("Azure Acme Line9", "91 alpha inp Flex Gl", 1, "1M")
	add("Azure Acme Line9", "9.1 alpha inp Dz", 2.2, "1M")
	add("Azure Acme Line9", "9.1 alpha opt Dz", 11, "1M")
	add("Azure Acme Line9", "9.1 alpha Batch inp Gl", 1, "1M")
	add("Azure Acme Line9", "9.1 alpha Batch opt Gl", 5, "1M")
	add("Azure Acme Line9", "9.1 alpha LongCo inp Gl", 4, "1M")
	add("Azure Acme Line9", "9.1 alpha beta inp Gl", 7, "1M")
	add("Azure Acme", "model-a 0416 Inp glbl", 0.003, "1K")
	add("Azure Acme", "model-a 0416 Outp glbl", 0.012, "1K")
	add("Azure Acme", "model-a 0801 Inp glbl", 0.005, "1K")
	add("Azure Acme", "model-a 0801 Outp glbl", 0.02, "1K")
	items = append(items, map[string]any{"skuName": "9.1 alpha inp Gl", "retailPrice": 100.0, "unitOfMeasure": "1M", "type": "Reservation"},
		map[string]any{"skuName": "9.1 alpha inp Gl", "retailPrice": 3.0, "unitOfMeasure": "1 Hour", "type": "Consumption"}, "not an item")
	return MeterRows(items)
}

func TestOnlyTokenMetersAreRetained(t *testing.T) {
	if rows := meters(); len(rows) != 18 {
		t.Errorf("got %d meters, want 18 token-priced consumption meters", len(rows))
	}
}

func TestMetersResolveModelPrices(t *testing.T) {
	standard, tiers, ok := Priced(meters(), []string{"line-9.1-alpha", "deployment-a"}, "", Want{Deployment: "global"})
	if !ok {
		t.Fatal("expected prices for model meters")
	}
	if standard.Input != "2" || standard.Output != "10" || standard.CacheRead != "0.2" || standard.CacheWrite != "2.5" {
		t.Errorf("unexpected standard price: %+v", standard)
	}
	if standard.Above != nil || standard.Threshold != 0 {
		t.Errorf("unexpected tiered threshold on standard price: %+v", standard)
	}
	if priority := tiers["priority"]; priority.Input != "4" || priority.Output != "20" {
		t.Errorf("unexpected priority price: %+v", priority)
	}
	if flex := tiers["flex"]; flex.Input != "1" {
		t.Errorf("unexpected flex price: %+v", flex)
	}
	if _, ok := tiers["batch"]; ok {
		t.Error("batch meters should not populate non-batch tiers")
	}
}

func TestDeploymentTypeSelectsMeters(t *testing.T) {
	zone, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted(azurefoundryconfig.ZoneEU, ""))
	if !ok || zone.Input != "2.2" || zone.Output != "11" {
		t.Errorf("unexpected Data Zone price: %+v, %v", zone, ok)
	}
	batch, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted("", "GlobalBatch"))
	if !ok || batch.Input != "1" || batch.Output != "5" {
		t.Errorf("unexpected batch price: %+v, %v", batch, ok)
	}
	if _, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted("", "DataZoneProvisionedManaged")); ok {
		t.Error("provisioned deployment should not have token pricing")
	}
	if _, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted(azurefoundryconfig.Regional, "")); ok {
		t.Error("model without regional meters should not have regional pricing")
	}
}

func TestVersionSelectsMeters(t *testing.T) {
	versioned, _, ok := Priced(meters(), []string{"model-a"}, "2026-04-16", Want{Deployment: "global"})
	if !ok || versioned.Input != "3" || versioned.Output != "12" {
		t.Errorf("unexpected versioned price: %+v, %v", versioned, ok)
	}
	if _, _, ok := Priced(meters(), []string{"model-a"}, "", Want{Deployment: "global"}); ok {
		t.Error("ambiguous multi-version meters should not match without a version")
	}
}

func TestUnmatchedModelHasNoPrice(t *testing.T) {
	for _, names := range [][]string{{"vendor/model-b"}, {""}, {"line-9.1"}} {
		if price, _, ok := Priced(meters(), names, "", Want{Deployment: "global"}); ok {
			t.Errorf("%q unexpectedly priced at %+v", names, price)
		}
	}
}

func TestDeploymentTypePrecedence(t *testing.T) {
	for _, c := range []struct {
		setting, sku string
		want         Want
	}{
		{"", "", Want{Deployment: "global"}},
		{"", "DataZoneStandard", Want{Deployment: "zone"}},
		{"", "Standard", Want{Deployment: "regional"}},
		{"", "GlobalProvisionedManaged", Want{Deployment: "global", No: true}},
		{azurefoundryconfig.Global, "DataZoneStandard", Want{Deployment: "global"}},
		{azurefoundryconfig.ZoneUS, "", Want{Deployment: "zone"}},
	} {
		if got := Wanted(c.setting, c.sku); got != c.want {
			t.Errorf("setting %q and SKU %q want %+v, got %+v", c.setting, c.sku, c.want, got)
		}
	}
}
