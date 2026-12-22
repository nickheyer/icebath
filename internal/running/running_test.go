package running

import (
	"sync"
	"testing"
)

// TestKeyIsSafeBesideUpdate verifies that reading the record key while another goroutine updates the record is no data race.
func TestKeyIsSafeBesideUpdate(t *testing.T) {
	self, err := Join(t.TempDir(), Process{Purpose: AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	key := self.Key()
	var group sync.WaitGroup
	group.Go(func() {
		for range 50 {
			if err := self.Update(func(p *Process) { p.Purpose = AsEmbedded }); err != nil {
				t.Error(err)
				return
			}
			if err := self.Update(func(p *Process) { p.Purpose = AsServer }); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 200 {
		if got := self.Key(); got != key {
			t.Fatalf("Key() = %q during updates, want %q", got, key)
		}
	}
	group.Wait()
}
