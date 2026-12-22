package vad

import (
	"slices"
	"testing"
)

func TestRingKeepsTheNewestItems(t *testing.T) {
	r := NewRing[int](3)
	for i := 1; i <= 5; i++ {
		r.Add(i)
	}
	if got := r.Items(); !slices.Equal(got, []int{3, 4, 5}) || r.Len() != 3 {
		t.Fatalf("Items() = %v (len %d), want [3 4 5]", got, r.Len())
	}
	items := r.Items()
	items[0] = 99
	if r.Items()[0] != 3 {
		t.Fatal("Items() shares its slice with the ring")
	}
	r.Reset()
	if r.Len() != 0 || len(r.Items()) != 0 {
		t.Fatal("Reset kept items")
	}
	one := NewRing[string](0)
	one.Add("a")
	one.Add("b")
	if got := one.Items(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("a ring with limit 0 kept %v, want only the newest item", got)
	}
}
