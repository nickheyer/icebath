package provider

import (
	"testing"

	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
)

// meters returns meters in the Azure Retail Prices API's naming styles, for test model ids that no provider uses.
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

func TestOnlyTokenMetersAreKept(t *testing.T) {
	if rows := meters(); len(rows) != 18 {
		t.Errorf("%d meters were kept, want the 18 consumption meters priced by tokens", len(rows))
	}
}

func TestTheMetersOfTheModelGiveItsPrices(t *testing.T) {
	standard, tiers, ok := Priced(meters(), []string{"line-9.1-alpha", "deployment-a"}, "", Want{Deployment: "global"})
	if !ok {
		t.Fatal("the model's meters did not give a price")
	}
	if standard.Input != "2" || standard.Output != "10" || standard.CacheRead != "0.2" || standard.CacheWrite != "2.5" {
		t.Errorf("the standard price is %+v", standard)
	}
	if standard.Above != nil || standard.Threshold != 0 {
		t.Errorf("a long prompt price was given a threshold no meter states: %+v", standard)
	}
	if priority := tiers["priority"]; priority.Input != "4" || priority.Output != "20" {
		t.Errorf("the priority price is %+v", priority)
	}
	if flex := tiers["flex"]; flex.Input != "1" {
		t.Errorf("the flex price is %+v", flex)
	}
	if _, ok := tiers["batch"]; ok {
		t.Error("the batch meters priced a tier of requests that are not batches")
	}
}

func TestTheDeploymentTypePicksTheMeters(t *testing.T) {
	zone, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted(azurefoundryconfig.ZoneEU, ""))
	if !ok || zone.Input != "2.2" || zone.Output != "11" {
		t.Errorf("the Data Zone price is %+v, %v", zone, ok)
	}
	batch, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted("", "GlobalBatch"))
	if !ok || batch.Input != "1" || batch.Output != "5" {
		t.Errorf("the batch price is %+v, %v", batch, ok)
	}
	if _, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted("", "DataZoneProvisionedManaged")); ok {
		t.Error("a provisioned deployment was priced by the token")
	}
	if _, _, ok := Priced(meters(), []string{"line-9.1-alpha"}, "", Wanted(azurefoundryconfig.Regional, "")); ok {
		t.Error("a model with no regional meters was priced as regional")
	}
}

func TestAVersionPicksItsMeters(t *testing.T) {
	versioned, _, ok := Priced(meters(), []string{"model-a"}, "2026-04-16", Want{Deployment: "global"})
	if !ok || versioned.Input != "3" || versioned.Output != "12" {
		t.Errorf("the price of the stated version is %+v, %v", versioned, ok)
	}
	if _, _, ok := Priced(meters(), []string{"model-a"}, "", Want{Deployment: "global"}); ok {
		t.Error("meters of two versions priced a model whose version no source states")
	}
}

func TestAModelNoMeterNamesHasNoPrice(t *testing.T) {
	for _, names := range [][]string{{"vendor/model-b"}, {""}, {"line-9.1"}} {
		if price, _, ok := Priced(meters(), names, "", Want{Deployment: "global"}); ok {
			t.Errorf("%q was priced at %+v", names, price)
		}
	}
}

func TestTheDeploymentTypeComesFromTheSettingThenTheListing(t *testing.T) {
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
