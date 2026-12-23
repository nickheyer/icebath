package registry_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/registry"
)

type recordingCloser struct {
	name   string
	closed *[]string
	err    error
}

func (c *recordingCloser) Close() error {
	*c.closed = append(*c.closed, c.name)
	return c.err
}

type plainItem struct {
	name string
}

func TestListCloseRepeatsInReverseOrder(t *testing.T) {
	var list registry.List[any]
	var closed []string
	first := &recordingCloser{name: "first", closed: &closed}
	middle := plainItem{name: "middle"}
	second := &recordingCloser{name: "second", closed: &closed}

	list.Register(first, middle, second)
	if got := list.Len(); got != 3 {
		t.Fatalf("Len() = %d, want 3", got)
	}

	all := list.All()
	if len(all) != 3 || all[0] != first || all[1] != middle || all[2] != second {
		t.Fatalf("All() = %v, want registration order", all)
	}
	all[0] = nil
	if list.All()[0] != first {
		t.Fatal("mutating slice returned by All modified the registry")
	}

	if err := list.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := list.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	want := []string{"second", "first", "second", "first"}
	if !slices.Equal(closed, want) {
		t.Fatalf("close order = %v, want %v", closed, want)
	}

	closed = nil
	third := &recordingCloser{name: "third", closed: &closed}
	list.Register(third)
	if got := list.Len(); got != 4 {
		t.Fatalf("Len() after Register = %d, want 4", got)
	}
	if err := list.Close(); err != nil {
		t.Fatalf("third Close() error = %v", err)
	}
	wantAfter := []string{"third", "second", "first"}
	if !slices.Equal(closed, wantAfter) {
		t.Fatalf("close order after Register = %v, want %v", closed, wantAfter)
	}
}

func TestListCloseJoinsErrors(t *testing.T) {
	var list registry.List[any]
	var closed []string
	errA := errors.New("close failed for a")
	errB := errors.New("close failed for b")
	list.Register(
		&recordingCloser{name: "a", closed: &closed, err: errA},
		&recordingCloser{name: "b", closed: &closed, err: errB},
	)

	err := list.Close()
	if !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Fatalf("Close() error = %v, want both errA and errB", err)
	}
	want := []string{"b", "a"}
	if !slices.Equal(closed, want) {
		t.Fatalf("close order = %v, want %v", closed, want)
	}
}
