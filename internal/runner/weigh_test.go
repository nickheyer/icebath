package runner

import (
	"slices"
	"testing"
)

func TestWeighTracksLeftServicesAndClonesForFilter(t *testing.T) {
	known := map[string]bool{}
	_, met, err := weigh([]Standing{{Service: Service{Name: "x"}, Up: true}}, []string{"x"}, known, UntilDown, false, nil)
	if err != nil || met {
		t.Fatalf("weigh(x up, down) = (met=%v, err=%v), want (false, nil)", met, err)
	}
	rows, met, err := weigh(nil, []string{"x"}, known, UntilDown, false, nil)
	if err != nil || !met || len(rows) != 0 {
		t.Fatalf("weigh(nil, [x] known, down) = (rows=%+v, met=%v, err=%v), want empty met", rows, met, err)
	}
	_, met, err = weigh(nil, []string{"x"}, known, UntilUp, false, nil)
	if err != nil || met {
		t.Fatalf("weigh(nil, [x] known, up) = (met=%v, err=%v), want (false, nil)", met, err)
	}
	if _, _, err := weigh(nil, []string{"y"}, known, UntilDown, false, nil); err == nil {
		t.Fatal("weigh(nil, [y] unknown, down) returned nil error, want unknown service error")
	}

	all := []Standing{
		{Service: Service{Name: "a", Claims: true}, Up: true},
		{Service: Service{Name: "b", Claims: true}, Up: true},
	}
	mutate := func(s []Standing) []Standing {
		return slices.DeleteFunc(s, func(r Standing) bool { return r.Name == "a" })
	}
	picked, met, err := weigh(all, nil, map[string]bool{}, UntilUp, false, mutate)
	if err != nil || !met || len(picked) != 1 || picked[0].Name != "b" {
		t.Fatalf("weigh with mutating filter = (picked=%+v, met=%v, err=%v)", picked, met, err)
	}
	if len(all) != 2 || all[0].Name != "a" || all[1].Name != "b" {
		t.Fatalf("weigh let mutating filter damage caller's slice: %+v", all)
	}
}
